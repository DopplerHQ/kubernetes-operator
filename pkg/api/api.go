package api

import (
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io/ioutil"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/DopplerHQ/kubernetes-operator/pkg/models"

	"github.com/DopplerHQ/kubernetes-operator/pkg/version"
)

const secretsDownloadFileKey = "DOPPLER_SECRETS_FILE"

type APIContext struct {
	Host      string
	APIKey    string
	VerifyTLS bool
}

type APIResponse struct {
	HTTPResponse *http.Response
	Body         []byte
}

type APIError struct {
	Err     error
	Message string
	// StatusCode is the HTTP status of the response the error came from, or 0 when there
	// was no response.
	StatusCode int
}

type ErrorResponse struct {
	Messages []string
	Success  bool
}

type QueryParam struct {
	Key   string
	Value string
}

func (e *APIError) Error() string {
	message := fmt.Sprintf("Doppler Error: %s", e.Message)
	if underlyingError := e.Err; underlyingError != nil {
		message = fmt.Sprintf("%s\n%s", message, underlyingError.Error())
	}
	return message
}

func isSuccess(statusCode int) bool {
	return (statusCode >= 200 && statusCode <= 299) || (statusCode >= 300 && statusCode <= 399)
}

func GetRequest(context APIContext, path string, headers map[string]string, params []QueryParam) (*APIResponse, *APIError) {
	url := fmt.Sprintf("%s%s", context.Host, path)
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return nil, &APIError{Err: err, Message: "Unable to form request"}
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	query := req.URL.Query()
	for _, param := range params {
		query.Add(param.Key, param.Value)
	}
	req.URL.RawQuery = query.Encode()

	return PerformRequest(context, req)
}

func PerformRequest(context APIContext, req *http.Request) (*APIResponse, *APIError) {
	client := &http.Client{Timeout: 10 * time.Second}

	userAgent := fmt.Sprintf("kubernetes-operator/%s", version.ControllerVersion)
	req.Header.Set("user-agent", userAgent)
	req.SetBasicAuth(context.APIKey, "")
	if req.Header.Get("accept") == "" {
		req.Header.Set("accept", "application/json")
	}

	tlsConfig := &tls.Config{
		MinVersion: tls.VersionTLS12,
	}

	if !context.VerifyTLS {
		tlsConfig.InsecureSkipVerify = true
	}

	client.Transport = &http.Transport{
		DisableKeepAlives: true,
		TLSClientConfig:   tlsConfig,
	}

	// #nosec G704 -- the host is taken from the DopplerSecret's host field, which has to
	// accept arbitrary customer-defined values so the operator can talk to on-prem Doppler
	// installations rather than only api.doppler.com.
	r, err := client.Do(req)
	if err != nil {
		return nil, &APIError{Err: err, Message: "Unable to load response"}
	}
	defer r.Body.Close()

	body, err := ioutil.ReadAll(r.Body)
	if err != nil {
		return &APIResponse{HTTPResponse: r, Body: nil}, &APIError{Err: err, Message: "Unable to load response data"}
	}
	response := &APIResponse{HTTPResponse: r, Body: body}

	if !isSuccess(r.StatusCode) {
		if contentType := r.Header.Get("content-type"); strings.HasPrefix(contentType, "application/json") {
			var errResponse ErrorResponse
			err := json.Unmarshal(body, &errResponse)
			if err != nil {
				return response, &APIError{Err: err, Message: "Unable to load response", StatusCode: r.StatusCode}
			}
			return response, &APIError{Err: nil, Message: strings.Join(errResponse.Messages, "\n"), StatusCode: r.StatusCode}
		}
		return nil, &APIError{Err: fmt.Errorf("%d status code; %d bytes", r.StatusCode, len(body)), Message: "Unable to load response", StatusCode: r.StatusCode}
	}
	return response, nil
}

// secretsDownloadParams builds the query parameters the v3 and v4 secrets downloads share.
func secretsDownloadParams(project string, config string, nameTransformer string, format string, secrets []string) []QueryParam {
	params := []QueryParam{}
	if project != "" {
		params = append(params, QueryParam{Key: "project", Value: project})
	}
	if config != "" {
		params = append(params, QueryParam{Key: "config", Value: config})
	}
	if len(secrets) > 0 {
		params = append(params, QueryParam{Key: "secrets", Value: strings.Join(secrets, ",")})
	}
	if nameTransformer != "" {
		params = append(params, QueryParam{Key: "name_transformer", Value: nameTransformer})
	}
	if format != "" {
		params = append(params, QueryParam{Key: "format", Value: format})
	}
	return params
}

func GetSecrets(context APIContext, lastETag string, project string, config string, nameTransformer string, format string, secrets []string) (*models.SecretsResult, *APIError) {
	headers := map[string]string{}
	if lastETag != "" {
		headers["If-None-Match"] = lastETag
	}

	params := secretsDownloadParams(project, config, nameTransformer, format, secrets)

	response, err := GetRequest(context, "/v3/configs/config/secrets/download", headers, params)
	if err != nil {
		return nil, err
	}

	if response.HTTPResponse.StatusCode == 304 {
		return &models.SecretsResult{Modified: false, Secrets: nil, ETag: ""}, nil
	}
	eTag := response.HTTPResponse.Header.Get("ETag")

	return secretsFromBody(response.Body, format, eTag)
}

// secretsFromBody turns the body of a secrets download into a result. With a format set the
// body is kept whole under DOPPLER_SECRETS_FILE, and otherwise it is parsed as a JSON object
// of secrets. v3 and v4 share it because the operator compares the data built from one with
// the data built from the other byte for byte.
func secretsFromBody(body []byte, format string, eTag string) (*models.SecretsResult, *APIError) {
	// Format defeats JSON parsing
	if format != "" {
		secrets := []models.Secret{{
			Name:  secretsDownloadFileKey,
			Value: string(body),
		}}
		return &models.SecretsResult{Modified: true, Secrets: secrets, ETag: eTag}, nil
	}

	result, modelErr := parseSecrets(body, eTag)
	if modelErr != nil {
		return nil, &APIError{Err: modelErr, Message: "Unable to parse secrets"}
	}
	return result, nil
}

// v4Host returns the host the v4 URLs are built on. spec.host is free text, and a trailing
// slash would give //v4/..., which misses the poll route, so the resource would never poll.
func v4Host(context APIContext) string {
	return strings.TrimRight(context.Host, "/")
}

// PollResult is the outcome of a v4 secrets change poll.
type PollResult int

const (
	PollCurrent PollResult = iota
	PollChanged
	PollUnavailable
	// PollHold is the server asking the client to keep the secrets it has, not to fall back
	// to another download, and to poll again after the returned delay.
	PollHold
)

// pollTimeout is the dedicated (short) timeout used for poll requests so that
// polling never blocks the caller's reconcile/poll loop.
const pollTimeout = 2 * time.Second

// The delay of a poll hold is clamped to [pollHoldMinDelay, pollHoldMaxDelay].
const (
	pollHoldMinDelay = time.Second
	pollHoldMaxDelay = 15 * time.Minute
)

// PollSecretsChange checks whether the secrets for a config have changed since the
// given etag. This hits the unauthenticated v4 poll endpoint via a status-code-only
// wire protocol: the etag is only ever sent in the quoted If-None-Match request
// header and must never appear in a URL, log line, or error message. There is no
// response body to parse on any status code. A 304 means the etag's epoch still
// matches (current); a 200 means it changed; a 503 or 429 with a delta-seconds
// Retry-After is a hold, returned with its delay clamped to [1s, 15m]. Any other
// status, timeout, or connection error is reported as PollUnavailable so callers can
// safely fall back to their existing polling/refresh strategy. The delay is zero for
// every result but PollHold.
func PollSecretsChange(context APIContext, etag string) (PollResult, time.Duration, error) {
	url := fmt.Sprintf("%s/v4/secrets/poll", v4Host(context))

	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return PollUnavailable, 0, fmt.Errorf("unable to build poll request: %w", err)
	}
	req.Header.Set("If-None-Match", fmt.Sprintf("%q", etag))
	req.Header.Set("Cache-Control", "no-store")
	req.Header.Set("user-agent", fmt.Sprintf("kubernetes-operator/%s", version.ControllerVersion))
	// Intentionally no Authorization header: this endpoint is unauthenticated by design.

	tlsConfig := &tls.Config{MinVersion: tls.VersionTLS12}
	if !context.VerifyTLS {
		tlsConfig.InsecureSkipVerify = true
	}
	client := &http.Client{
		Timeout:   pollTimeout,
		Transport: &http.Transport{DisableKeepAlives: true, TLSClientConfig: tlsConfig},
		// The etag is a bearer capability. Following a redirect would forward it to another
		// origin and trust that origin's answer, so a redirect is returned as it is and
		// reported as PollUnavailable below.
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	resp, err := client.Do(req)
	if err != nil {
		return PollUnavailable, 0, fmt.Errorf("unable to poll for secrets changes: %w", err)
	}
	defer resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusNotModified:
		return PollCurrent, 0, nil
	case http.StatusOK:
		return PollChanged, 0, nil
	default:
		if delay, ok := pollHoldDelay(resp); ok {
			return PollHold, delay, nil
		}
		// Deliberately report only the status code: the response has no body to parse
		// under the new protocol, and the etag must never appear in an error string
		// that callers may log.
		return PollUnavailable, 0, fmt.Errorf("poll request failed with HTTP %d", resp.StatusCode)
	}
}

// pollHoldDelay reports whether a poll response is a hold, and its delay clamped to
// [pollHoldMinDelay, pollHoldMaxDelay]. A hold is a 503 or 429 whose Retry-After is a
// non-negative integer number of seconds. An HTTP-date, a missing header or any other value
// is not a hold, so the response stays an ordinary poll failure. A number too large to parse
// is still a number of seconds, and is clamped like any other.
func pollHoldDelay(resp *http.Response) (time.Duration, bool) {
	if resp.StatusCode != http.StatusServiceUnavailable && resp.StatusCode != http.StatusTooManyRequests {
		return 0, false
	}
	seconds, err := strconv.ParseUint(resp.Header.Get("Retry-After"), 10, 64)
	if err != nil && !errors.Is(err, strconv.ErrRange) {
		return 0, false
	}
	// Compare in seconds before converting, so a large value cannot overflow the Duration.
	if err != nil || seconds > uint64(pollHoldMaxDelay/time.Second) {
		return pollHoldMaxDelay, true
	}
	return max(time.Duration(seconds)*time.Second, pollHoldMinDelay), true
}

// GetSecretsV4Result is the result of a GetSecretsV4 call.
type GetSecretsV4Result struct {
	SecretsResult *models.SecretsResult
	// APISupported is false ONLY when the server responded 501 (Not Implemented). The design
	// reserves 501 as the server's signal to stop using v4, and no server sends it today.
	// Callers treat it as sticky and fall back to GetSecrets (v3).
	APISupported bool
}

// GetSecretsV4 mirrors GetSecrets but downloads against the v4 endpoint, which never
// accepts If-None-Match and instead returns a fresh etag via the X-Poll-ETag response
// header (empty when the server could not store one). A 501 response is reported via
// APISupported=false rather than as an error: it is the sticky v3-only signal. Any other
// status than 200 is an error, a 404 included. A v4 server answers 404 for a config that
// does not exist, since v4 never creates one (v3 creates a personal config on first access),
// and a server with v4 switched off, or one that predates v4, answers 404 too.
func GetSecretsV4(context APIContext, project string, config string, nameTransformer string, format string, secrets []string) (*GetSecretsV4Result, *APIError) {
	params := secretsDownloadParams(project, config, nameTransformer, format, secrets)

	context.Host = v4Host(context)
	response, err := GetRequest(context, "/v4/configs/config/secrets/download", nil, params)
	if err != nil {
		if err.StatusCode == http.StatusNotImplemented {
			// Reserved as the server's signal to stop using v4: sticky, fall back to v3.
			return &GetSecretsV4Result{SecretsResult: nil, APISupported: false}, nil
		}
		return nil, err
	}

	if statusCode := response.HTTPResponse.StatusCode; statusCode != http.StatusOK {
		// The v4 download answers 200 or an error. Any other status (a 204 or 304 from
		// something in between, say) carries no payload, and with a format set its empty
		// body would be stored as the secrets file.
		return nil, &APIError{Err: fmt.Errorf("%d status code; %d bytes", statusCode, len(response.Body)), Message: "Unable to load response", StatusCode: statusCode}
	}

	result, parseErr := secretsFromBody(response.Body, format, "")
	if parseErr != nil {
		return nil, parseErr
	}
	result.PollETag = response.HTTPResponse.Header.Get("X-Poll-ETag")
	return &GetSecretsV4Result{SecretsResult: result, APISupported: true}, nil
}

func parseSecrets(response []byte, eTag string) (*models.SecretsResult, error) {
	var result map[string]string
	err := json.Unmarshal(response, &result)
	if err != nil {
		return nil, err
	}

	secrets := make([]models.Secret, 0)
	for key, value := range result {
		secret := models.Secret{Name: key, Value: value}
		secrets = append(secrets, secret)
	}
	sort.Slice(secrets, func(i, j int) bool {
		return secrets[i].Name < secrets[j].Name
	})
	return &models.SecretsResult{Modified: true, Secrets: secrets, ETag: eTag}, nil
}
