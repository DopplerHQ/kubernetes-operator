package api

import (
	"fmt"
	"io/ioutil"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const testEtag = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcd"

func testAPIContext(url string) APIContext {
	return APIContext{Host: url, APIKey: "apiKey123", VerifyTLS: true}
}

func TestPollSecretsChangeCurrent(t *testing.T) {
	var capturedMethod string
	var capturedPath string
	var capturedAuth string
	var capturedIfNoneMatch string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		capturedMethod = r.Method
		capturedPath = r.URL.Path
		capturedAuth = r.Header.Get("Authorization")
		capturedIfNoneMatch = r.Header.Get("If-None-Match")
		w.WriteHeader(http.StatusNotModified)
	}))
	defer server.Close()

	result, _, err := PollSecretsChange(testAPIContext(server.URL), testEtag)
	if err != nil {
		t.Fatalf("expected no error, got %+v", err)
	}
	if result != PollCurrent {
		t.Fatalf("expected PollCurrent, got %v", result)
	}
	if capturedMethod != http.MethodGet {
		t.Fatalf("expected GET, got %s", capturedMethod)
	}
	if capturedPath != "/v4/secrets/poll" {
		t.Fatalf("expected path /v4/secrets/poll, got %s", capturedPath)
	}
	if capturedAuth != "" {
		t.Fatalf("expected no Authorization header on poll request, got %q", capturedAuth)
	}
	expectedIfNoneMatch := fmt.Sprintf("%q", testEtag)
	if capturedIfNoneMatch != expectedIfNoneMatch {
		t.Fatalf("expected quoted canonical If-None-Match %s, got %s", expectedIfNoneMatch, capturedIfNoneMatch)
	}
}

func TestPollSecretsChangeChanged(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	result, _, err := PollSecretsChange(testAPIContext(server.URL), testEtag)
	if err != nil {
		t.Fatalf("expected no error, got %+v", err)
	}
	if result != PollChanged {
		t.Fatalf("expected PollChanged, got %v", result)
	}
}

// TestPollSecretsChangeMapping exercises the full status-code mapping table: 304 → current,
// 200 → changed, and everything else → unavailable.
func TestPollSecretsChangeMapping(t *testing.T) {
	cases := []struct {
		name       string
		statusCode int
		expected   PollResult
	}{
		{"NotModified", http.StatusNotModified, PollCurrent},
		{"OK", http.StatusOK, PollChanged},
		{"BadRequest", http.StatusBadRequest, PollUnavailable},
		{"ServiceUnavailable", http.StatusServiceUnavailable, PollUnavailable},
		{"NotFound", http.StatusNotFound, PollUnavailable},
		{"NotImplemented", http.StatusNotImplemented, PollUnavailable},
		{"InternalServerError", http.StatusInternalServerError, PollUnavailable},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.statusCode)
			}))
			defer server.Close()

			result, _, err := PollSecretsChange(testAPIContext(server.URL), testEtag)
			if result != tc.expected {
				t.Fatalf("status %d: expected %v, got %v", tc.statusCode, tc.expected, result)
			}
			if tc.expected == PollUnavailable && err == nil {
				t.Fatalf("status %d: expected an error", tc.statusCode)
			}
			if tc.expected != PollUnavailable && err != nil {
				t.Fatalf("status %d: expected no error, got %+v", tc.statusCode, err)
			}
		})
	}
}

// A hold is a 503 or 429 with a delta-seconds Retry-After, and its delay is clamped to
// [1s, 15m]. Anything else stays an ordinary failure, including an HTTP-date Retry-After.
func TestPollSecretsChangeHold(t *testing.T) {
	cases := []struct {
		name       string
		statusCode int
		retryAfter string // "" sends no Retry-After header
		expected   PollResult
		delay      time.Duration
	}{
		{"503WithRetryAfter", http.StatusServiceUnavailable, "30", PollHold, 30 * time.Second},
		{"429WithRetryAfter", http.StatusTooManyRequests, "120", PollHold, 2 * time.Minute},
		{"503WithoutRetryAfter", http.StatusServiceUnavailable, "", PollUnavailable, 0},
		{"429WithoutRetryAfter", http.StatusTooManyRequests, "", PollUnavailable, 0},
		{"503WithHTTPDate", http.StatusServiceUnavailable, "Wed, 21 Oct 2026 07:28:00 GMT", PollUnavailable, 0},
		{"503WithNegative", http.StatusServiceUnavailable, "-5", PollUnavailable, 0},
		{"503WithFraction", http.StatusServiceUnavailable, "1.5", PollUnavailable, 0},
		{"503WithGarbage", http.StatusServiceUnavailable, "soon", PollUnavailable, 0},
		{"500WithRetryAfter", http.StatusInternalServerError, "30", PollUnavailable, 0},
		{"502WithRetryAfter", http.StatusBadGateway, "30", PollUnavailable, 0},
		{"ZeroClampedUp", http.StatusServiceUnavailable, "0", PollHold, time.Second},
		{"AtMaximum", http.StatusServiceUnavailable, "900", PollHold, 15 * time.Minute},
		{"AboveMaximumClampedDown", http.StatusServiceUnavailable, "901", PollHold, 15 * time.Minute},
		{"MaxUint64ClampedDown", http.StatusTooManyRequests, "18446744073709551615", PollHold, 15 * time.Minute},
		{"OverflowNotAHold", http.StatusTooManyRequests, "99999999999999999999999", PollUnavailable, 0},
		{"OverflowWithJunkNotAHold", http.StatusTooManyRequests, "99999999999999999999999junk", PollUnavailable, 0},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.retryAfter != "" {
					w.Header().Set("Retry-After", tc.retryAfter)
				}
				w.WriteHeader(tc.statusCode)
			}))
			defer server.Close()

			result, delay, err := PollSecretsChange(testAPIContext(server.URL), testEtag)
			if result != tc.expected {
				t.Fatalf("expected %v, got %v", tc.expected, result)
			}
			if delay != tc.delay {
				t.Fatalf("expected delay %v, got %v", tc.delay, delay)
			}
			if tc.expected == PollHold && err != nil {
				t.Fatalf("expected no error for a hold, got %+v", err)
			}
			if tc.expected == PollUnavailable {
				if err == nil {
					t.Fatalf("expected an error")
				}
				if strings.Contains(err.Error(), testEtag) {
					t.Fatalf("error must never contain the etag: %v", err)
				}
			}
		})
	}
}

func TestPollSecretsChangeTimeout(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// hang well beyond the expected ~2s client timeout
		time.Sleep(5 * time.Second)
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	start := time.Now()
	result, _, err := PollSecretsChange(testAPIContext(server.URL), testEtag)
	elapsed := time.Since(start)

	if result != PollUnavailable {
		t.Fatalf("expected PollUnavailable, got %v", result)
	}
	if err == nil {
		t.Fatalf("expected an error on timeout")
	}
	if elapsed < 1*time.Second || elapsed > 4*time.Second {
		t.Fatalf("expected request to time out around 2s, took %v", elapsed)
	}
}

func TestPollSecretsChangeConnectionError(t *testing.T) {
	// Point at a closed server to force a connection error.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	server.Close()

	result, _, err := PollSecretsChange(testAPIContext(server.URL), testEtag)
	if result != PollUnavailable {
		t.Fatalf("expected PollUnavailable, got %v", result)
	}
	if err == nil {
		t.Fatalf("expected an error on connection failure")
	}
}

func TestPollSecretsChangeNoBody(t *testing.T) {
	var capturedMethod string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		capturedMethod = r.Method
		body, _ := ioutil.ReadAll(r.Body)
		if len(body) != 0 {
			t.Errorf("expected empty request body, got %q", body)
		}
		w.WriteHeader(http.StatusNotModified)
	}))
	defer server.Close()

	_, _, _ = PollSecretsChange(testAPIContext(server.URL), testEtag)
	if capturedMethod != http.MethodGet {
		t.Fatalf("expected GET, got %s", capturedMethod)
	}
}

func TestPollSecretsChangeEtagNeverInURL(t *testing.T) {
	var capturedURL string
	var capturedRawQuery string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		capturedURL = r.URL.String()
		capturedRawQuery = r.URL.RawQuery
		w.WriteHeader(http.StatusNotModified)
	}))
	defer server.Close()

	_, _, _ = PollSecretsChange(testAPIContext(server.URL), testEtag)

	if strings.Contains(capturedURL, testEtag) {
		t.Fatalf("etag must ride in the If-None-Match header, not the URL: %s", capturedURL)
	}
	if capturedRawQuery != "" {
		t.Fatalf("expected no query params, got %s", capturedRawQuery)
	}
}

// The poll etag is a bearer capability. Following a redirect would send it to whatever origin
// the redirect names, and trust that origin's answer.
func TestPollSecretsChangeDoesNotFollowRedirects(t *testing.T) {
	var targetRequests int32
	var forwardedEtag string
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&targetRequests, 1)
		forwardedEtag = r.Header.Get("If-None-Match")
		w.WriteHeader(http.StatusNotModified)
	}))
	defer target.Close()

	for _, status := range []int{http.StatusMovedPermanently, http.StatusFound, http.StatusTemporaryRedirect, http.StatusPermanentRedirect} {
		t.Run(fmt.Sprintf("%d", status), func(t *testing.T) {
			origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				http.Redirect(w, r, target.URL+"/v4/secrets/poll", status)
			}))
			defer origin.Close()

			result, _, err := PollSecretsChange(testAPIContext(origin.URL), testEtag)

			if result != PollUnavailable {
				t.Errorf("expected PollUnavailable for a redirect, got %v", result)
			}
			if err == nil {
				t.Errorf("expected an error for a redirect")
			}
			if requests := atomic.LoadInt32(&targetRequests); requests != 0 {
				t.Errorf("expected the redirect not to be followed, but the target got %d requests with If-None-Match %q", requests, forwardedEtag)
			}
		})
	}
}

func TestGetSecretsV4CapturesPollETag(t *testing.T) {
	var capturedPath string
	var capturedAuth string
	var capturedIfNoneMatch string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		capturedPath = r.URL.Path
		capturedAuth = r.Header.Get("Authorization")
		capturedIfNoneMatch = r.Header.Get("If-None-Match")
		w.Header().Set("X-Poll-ETag", testEtag)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"FOO":"bar"}`))
	}))
	defer server.Close()

	result, err := GetSecretsV4(testAPIContext(server.URL), "proj", "cfg", "", "", nil)
	if err != nil {
		t.Fatalf("expected no error, got %+v", err)
	}
	if capturedPath != "/v4/configs/config/secrets/download" {
		t.Fatalf("expected path /v4/configs/config/secrets/download, got %s", capturedPath)
	}
	if capturedAuth == "" {
		t.Fatalf("expected an Authorization header on the download request")
	}
	if capturedIfNoneMatch != "" {
		t.Fatalf("expected no If-None-Match header to be sent, got %s", capturedIfNoneMatch)
	}
	if !result.APISupported {
		t.Fatalf("expected APISupported to be true on 200")
	}
	if result.SecretsResult.PollETag != testEtag {
		t.Fatalf("expected PollETag %s, got %s", testEtag, result.SecretsResult.PollETag)
	}
	if len(result.SecretsResult.Secrets) != 1 || result.SecretsResult.Secrets[0].Name != "FOO" {
		t.Fatalf("expected secret FOO to be parsed, got %+v", result.SecretsResult.Secrets)
	}
}

func TestGetSecretsV4NoPollETagWhenAbsent(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{}`))
	}))
	defer server.Close()

	result, err := GetSecretsV4(testAPIContext(server.URL), "proj", "cfg", "", "", nil)
	if err != nil {
		t.Fatalf("expected no error, got %+v", err)
	}
	if result.SecretsResult.PollETag != "" {
		t.Fatalf("expected empty PollETag, got %s", result.SecretsResult.PollETag)
	}
}

// A 404 from the v4 download is an ordinary error. The server's own message says whether the
// config is missing or the route is, which a fixed message cannot.
func TestGetSecretsV4NotFoundIsAnErrorWithTheServersMessage(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"messages":["Could not find requested config 'cfg'"],"success":false}`))
	}))
	defer server.Close()

	result, err := GetSecretsV4(testAPIContext(server.URL), "proj", "cfg", "", "", nil)
	if err == nil {
		t.Fatalf("expected an error for 404, got %+v", result)
	}
	if err.StatusCode != http.StatusNotFound {
		t.Fatalf("expected the error to carry status 404, got %d", err.StatusCode)
	}
	if !strings.Contains(err.Error(), "Could not find requested config 'cfg'") {
		t.Fatalf("expected the error to carry the server's message, got %q", err.Error())
	}
}

func TestGetSecretsV4NotImplementedMeansAPIUnsupported(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotImplemented)
	}))
	defer server.Close()

	result, err := GetSecretsV4(testAPIContext(server.URL), "proj", "cfg", "", "", nil)
	if err != nil {
		t.Fatalf("expected no error for 501 (caller falls back to v3), got %+v", err)
	}
	// A 501 is reserved as the server's signal to stop using v4: the sticky signal.
	if result.APISupported {
		t.Fatalf("expected APISupported to be false on 501")
	}
}

func TestGetSecretsV4OtherErrorStatusReturnsError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"messages":["boom"],"success":false}`))
	}))
	defer server.Close()

	result, err := GetSecretsV4(testAPIContext(server.URL), "proj", "cfg", "", "", nil)
	if err == nil {
		t.Fatalf("expected an error for 500")
	}
	if result != nil {
		t.Fatalf("expected nil result on error, got %+v", result)
	}
}

// spec.host is free text. A trailing slash must not turn the v4 paths into //v4/..., which
// misses the poll route and leaves the DopplerSecret never polling.
func TestV4RequestsTolerateATrailingSlashOnTheHost(t *testing.T) {
	var paths []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		w.Header().Set("X-Poll-ETag", testEtag)
		_, _ = w.Write([]byte(`{}`))
	}))
	defer server.Close()

	if _, _, err := PollSecretsChange(testAPIContext(server.URL+"/"), testEtag); err != nil {
		t.Fatalf("poll: %v", err)
	}
	if _, err := GetSecretsV4(testAPIContext(server.URL+"/"), "proj", "cfg", "", "", nil); err != nil {
		t.Fatalf("download: %v", err)
	}

	want := []string{"/v4/secrets/poll", "/v4/configs/config/secrets/download"}
	if len(paths) != len(want) || paths[0] != want[0] || paths[1] != want[1] {
		t.Fatalf("expected request paths %v, got %v", want, paths)
	}
}

// spec.host is free text. A host that does not parse as a URL must come back as an error.
func TestGetSecretsReturnsAnErrorForAnUnparsableHost(t *testing.T) {
	result, err := GetSecrets(testAPIContext("https://api.doppler.com\n"), "", "proj", "cfg", "", "", nil)
	if err == nil {
		t.Fatalf("expected an error for an unparsable host, got %+v", result)
	}

	v4Result, err := GetSecretsV4(testAPIContext("https://api.doppler.com\n"), "proj", "cfg", "", "", nil)
	if err == nil {
		t.Fatalf("expected a v4 error for an unparsable host, got %+v", v4Result)
	}
}

// A v4 download answers 200 or fails. Any other status has no payload to trust, and with a
// format set its empty body would otherwise be stored as the secrets file.
func TestGetSecretsV4RequiresStatusOK(t *testing.T) {
	for _, status := range []int{http.StatusNoContent, http.StatusNotModified} {
		for _, format := range []string{"", "env"} {
			t.Run(fmt.Sprintf("%d format=%q", status, format), func(t *testing.T) {
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("X-Poll-ETag", testEtag)
					w.WriteHeader(status)
				}))
				defer server.Close()

				result, err := GetSecretsV4(testAPIContext(server.URL), "proj", "cfg", "", format, nil)
				if err == nil {
					t.Fatalf("expected an error for HTTP %d, got %+v", status, result.SecretsResult)
				}
			})
		}
	}
}

func TestGetSecretsV4FormatBypassesJSONParsing(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`FOO=bar`))
	}))
	defer server.Close()

	result, err := GetSecretsV4(testAPIContext(server.URL), "proj", "cfg", "", "env", nil)
	if err != nil {
		t.Fatalf("expected no error, got %+v", err)
	}
	if len(result.SecretsResult.Secrets) != 1 || result.SecretsResult.Secrets[0].Value != "FOO=bar" {
		t.Fatalf("expected format download to bypass JSON parsing, got %+v", result.SecretsResult.Secrets)
	}
}

func TestGetSecretsV4QueryParams(t *testing.T) {
	var capturedQuery map[string][]string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		capturedQuery = r.URL.Query()
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{}`))
	}))
	defer server.Close()

	_, err := GetSecretsV4(testAPIContext(server.URL), "proj", "cfg", "upper", "", []string{"FOO", "BAR"})
	if err != nil {
		t.Fatalf("expected no error, got %+v", err)
	}
	if got := capturedQuery["project"]; len(got) != 1 || got[0] != "proj" {
		t.Fatalf("expected project=proj, got %v", got)
	}
	if got := capturedQuery["config"]; len(got) != 1 || got[0] != "cfg" {
		t.Fatalf("expected config=cfg, got %v", got)
	}
	if got := capturedQuery["name_transformer"]; len(got) != 1 || got[0] != "upper" {
		t.Fatalf("expected name_transformer=upper, got %v", got)
	}
	if got := capturedQuery["secrets"]; len(got) != 1 || got[0] != "FOO,BAR" {
		t.Fatalf("expected secrets=FOO,BAR, got %v", got)
	}
}
