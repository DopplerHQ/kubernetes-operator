package controllers

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrllog "sigs.k8s.io/controller-runtime/pkg/log"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	secretsv1alpha1 "github.com/DopplerHQ/kubernetes-operator/api/v1alpha1"
)

// stubDopplerAPI is an httptest server that emulates the Doppler v3/v4 endpoints and
// records how many times the v4 download endpoint is hit, so tests can assert a poll
// "current" reconcile performed ZERO downloads.
type stubDopplerAPI struct {
	server           *httptest.Server
	v4Downloads      int32
	v3Downloads      int32 // v3 requests answered in full
	v3NotModified    int32 // v3 requests answered 304 because If-None-Match matched the ETag
	pollRequests     int32
	pollStatus       string // "current" or "changed"
	pollUnavailable  bool   // when true, /v4/secrets/poll returns 503 to simulate an outage
	pollRetryAfter   string // when non-empty, /v4/secrets/poll returns 503 with this Retry-After, a hold
	v4DownloadStatus int    // when non-zero, /v4/configs/config/secrets/download returns this status
	omitPollETag     bool   // when true, the v4 download leaves out X-Poll-ETag, as the server does when its Redis is down
	secretsPayload   map[string]string
	pollETag         string
	v3ETag           string
}

func newStubDopplerAPI() *stubDopplerAPI {
	s := &stubDopplerAPI{
		pollStatus:     "current",
		secretsPayload: map[string]string{"HELLO": "world", "DOPPLER_PROJECT": "proj", "DOPPLER_CONFIG": "cfg"},
		pollETag:       "poll-etag-1",
		v3ETag:         "v3-etag-1",
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/v4/secrets/poll", func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&s.pollRequests, 1)
		if s.pollUnavailable {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		if s.pollRetryAfter != "" {
			w.Header().Set("Retry-After", s.pollRetryAfter)
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		// Status-code-only wire protocol: no response body. 304 == current (etag's
		// epoch still matches), 200 == changed.
		switch s.pollStatus {
		case "current":
			w.WriteHeader(http.StatusNotModified)
		default:
			w.WriteHeader(http.StatusOK)
		}
	})
	mux.HandleFunc("/v4/configs/config/secrets/download", func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&s.v4Downloads, 1)
		if s.v4DownloadStatus != 0 {
			w.WriteHeader(s.v4DownloadStatus)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if !s.omitPollETag {
			w.Header().Set("X-Poll-ETag", s.pollETag)
		}
		_ = json.NewEncoder(w).Encode(s.secretsPayload)
	})
	mux.HandleFunc("/v3/configs/config/secrets/download", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("If-None-Match") == s.v3ETag {
			atomic.AddInt32(&s.v3NotModified, 1)
			w.WriteHeader(http.StatusNotModified)
			return
		}
		atomic.AddInt32(&s.v3Downloads, 1)
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("ETag", s.v3ETag)
		_ = json.NewEncoder(w).Encode(s.secretsPayload)
	})
	s.server = httptest.NewServer(mux)
	return s
}

func (s *stubDopplerAPI) Close() { s.server.Close() }

// secretWriteCountingClient counts the Secret creates and updates made through it.
type secretWriteCountingClient struct {
	client.Client
	secretWrites int32
}

func (c *secretWriteCountingClient) Create(ctx context.Context, obj client.Object, opts ...client.CreateOption) error {
	if _, ok := obj.(*corev1.Secret); ok {
		atomic.AddInt32(&c.secretWrites, 1)
	}
	return c.Client.Create(ctx, obj, opts...)
}

func (c *secretWriteCountingClient) Update(ctx context.Context, obj client.Object, opts ...client.UpdateOption) error {
	if _, ok := obj.(*corev1.Secret); ok {
		atomic.AddInt32(&c.secretWrites, 1)
	}
	return c.Client.Update(ctx, obj, opts...)
}

// laggingSecretCache stands in for the filtered Secret cache before it has seen the latest
// write to one secret: it serves an older copy of that secret and knows no other.
type laggingSecretCache struct {
	stale *corev1.Secret
}

func (c laggingSecretCache) Get(_ context.Context, key client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
	if key.Namespace != c.stale.Namespace || key.Name != c.stale.Name {
		return apierrors.NewNotFound(schema.GroupResource{Resource: "secrets"}, key.Name)
	}
	c.stale.DeepCopyInto(obj.(*corev1.Secret))
	return nil
}

func (laggingSecretCache) List(_ context.Context, _ client.ObjectList, _ ...client.ListOption) error {
	return nil
}

// pollKey is the name poll state is kept under for a DopplerSecret.
func pollKey(dsecret secretsv1alpha1.DopplerSecret) types.NamespacedName {
	return types.NamespacedName{Namespace: dsecret.Namespace, Name: dsecret.Name}
}

// storedIdentity returns the identity poll state holds for a DopplerSecret.
func storedIdentity(rec *DopplerSecretReconciler, dsecret secretsv1alpha1.DopplerSecret) pollIdentity {
	st, ok := rec.PollStates.get(pollKey(dsecret))
	Expect(ok).To(BeTrue(), "poll state should exist")
	return pollIdentity{key: pollKey(dsecret), uid: dsecret.UID, generation: dsecret.Generation, tokenSecretRV: st.tokenSecretRV}
}

var _ = Describe("Poll-first reconcile", func() {
	const (
		ns             = "default"
		tokenName      = "poll-token"
		managedName    = "poll-managed"
		dopplerSecName = "poll-dopplersecret"
	)

	var (
		ctx     context.Context
		stub    *stubDopplerAPI
		rec     *DopplerSecretReconciler
		dsecret secretsv1alpha1.DopplerSecret
	)

	BeforeEach(func() {
		ctx = context.Background()
		stub = newStubDopplerAPI()

		// Token secret with a service token.
		tokenSecret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: tokenName, Namespace: ns},
			Data:       map[string][]byte{"serviceToken": []byte("dp.st.fake")},
		}
		Expect(k8sClient.Create(ctx, tokenSecret)).To(Succeed())

		dsecret = secretsv1alpha1.DopplerSecret{
			ObjectMeta: metav1.ObjectMeta{Name: dopplerSecName, Namespace: ns},
			Spec: secretsv1alpha1.DopplerSecretSpec{
				Host:             stub.server.URL,
				VerifyTLS:        false,
				TokenSecretRef:   secretsv1alpha1.TokenSecretReference{Name: tokenName, Namespace: ns},
				ManagedSecretRef: secretsv1alpha1.ManagedSecretReference{Name: managedName, Namespace: ns, Type: string(corev1.SecretTypeOpaque)},
			},
		}
		Expect(k8sClient.Create(ctx, &dsecret)).To(Succeed())
		// Fetch to populate UID/generation.
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: dopplerSecName, Namespace: ns}, &dsecret)).To(Succeed())

		rec = &DopplerSecretReconciler{
			Client:     k8sClient,
			Log:        ctrllog.Log,
			Scheme:     k8sClient.Scheme(),
			PollStates: newPollStates(),
		}
	})

	AfterEach(func() {
		stub.Close()
		_ = k8sClient.Delete(ctx, &dsecret)
		managed := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: managedName, Namespace: ns}}
		_ = k8sClient.Delete(ctx, managed)
		token := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: tokenName, Namespace: ns}}
		_ = k8sClient.Delete(ctx, token)
	})

	It("does not rewrite the managed secret or hit the v4 download endpoint on a poll-current reconcile", func() {
		// First reconcile: v4 adoption downloads secrets and stores an etag.
		Expect(rec.UpdateSecret(ctx, dsecret)).To(Succeed())
		Expect(atomic.LoadInt32(&stub.v4Downloads)).To(Equal(int32(1)), "adoption should perform exactly one v4 download")

		managed := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: managedName, Namespace: ns}, managed)).To(Succeed())
		firstResourceVersion := managed.ResourceVersion
		Expect(managed.Data).To(HaveKeyWithValue("HELLO", []byte("world")))

		// Second reconcile: poll reports "current".
		stub.pollStatus = "current"
		downloadsBefore := atomic.LoadInt32(&stub.v4Downloads)

		// Re-fetch to get the current managed secret for the reconcile input.
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: dopplerSecName, Namespace: ns}, &dsecret)).To(Succeed())
		Expect(rec.UpdateSecret(ctx, dsecret)).To(Succeed())

		// The poll endpoint was consulted...
		Expect(atomic.LoadInt32(&stub.pollRequests)).To(BeNumerically(">=", 1))
		// ...but ZERO additional v4 downloads happened.
		Expect(atomic.LoadInt32(&stub.v4Downloads)).To(Equal(downloadsBefore), "poll-current must not download")
		// ...and no v3 download either.
		Expect(atomic.LoadInt32(&stub.v3Downloads)).To(Equal(int32(0)))

		// The managed secret was NOT rewritten.
		managedAfter := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: managedName, Namespace: ns}, managedAfter)).To(Succeed())
		Expect(managedAfter.ResourceVersion).To(Equal(firstResourceVersion), "managed secret must not be rewritten on poll-current")
	})

	It("downloads via v4 and rewrites the managed secret on a poll-changed reconcile", func() {
		Expect(rec.UpdateSecret(ctx, dsecret)).To(Succeed())
		downloadsAfterAdoption := atomic.LoadInt32(&stub.v4Downloads)

		// After the v4 adoption write, the version annotation must be non-empty (C1:
		// the v4 write path mints a fresh random version rather than leaving the
		// always-empty v4 ETag, which would break deployment auto-reload. On later
		// writes this random version is carried forward unchanged whenever the newly
		// fetched data is byte-identical to the existing managed Secret's data, so a
		// reload only fires when content actually changes — see
		// computeV4VersionAnnotation).
		managedBefore := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: managedName, Namespace: ns}, managedBefore)).To(Succeed())
		versionBefore := managedBefore.Annotations[kubeSecretVersionAnnotation]
		Expect(versionBefore).ToNot(BeEmpty(), "v4 write must set a non-empty version annotation")

		stub.pollStatus = "changed"
		stub.secretsPayload = map[string]string{"HELLO": "planet", "DOPPLER_PROJECT": "proj", "DOPPLER_CONFIG": "cfg"}

		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: dopplerSecName, Namespace: ns}, &dsecret)).To(Succeed())
		Expect(rec.UpdateSecret(ctx, dsecret)).To(Succeed())

		Expect(atomic.LoadInt32(&stub.v4Downloads)).To(Equal(downloadsAfterAdoption+1), "poll-changed must download once")
		managed := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: managedName, Namespace: ns}, managed)).To(Succeed())
		Expect(managed.Data).To(HaveKeyWithValue("HELLO", []byte("planet")))

		// The version annotation must be non-empty AND differ from before, so
		// ReconcileDeployment sees a change and triggers a reload.
		versionAfter := managed.Annotations[kubeSecretVersionAnnotation]
		Expect(versionAfter).ToNot(BeEmpty(), "v4 write must set a non-empty version annotation")
		Expect(versionAfter).ToNot(Equal(versionBefore), "version annotation must change when payload changes")
	})

	It("recreates a managed secret deleted while the poll reports current", func() {
		Expect(rec.UpdateSecret(ctx, dsecret)).To(Succeed())
		managed := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: managedName, Namespace: ns}, managed)).To(Succeed())
		Expect(k8sClient.Delete(ctx, managed)).To(Succeed())

		stub.pollStatus = "current"
		Expect(rec.UpdateSecret(ctx, dsecret)).To(Succeed())

		recreated := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: managedName, Namespace: ns}, recreated)).To(Succeed(), "a missing managed secret must be recreated even when the poll reports current")
		Expect(recreated.Data).To(HaveKeyWithValue("HELLO", []byte("world")))
		Expect(recreated.UID).ToNot(Equal(managed.UID))
	})

	// --- v3 fallback. A secret last written through v4 carries a local random version, and a
	// secret whose data is unchanged is not rewritten, so the version annotation can never
	// match the server's v3 ETag. Without the ETag remembered in memory, every fallback resync
	// downloads everything, which matters most when the poll service is down for everyone. ---

	It("downloads once and then gets not-modified across consecutive v3 fallbacks", func() {
		Expect(rec.UpdateSecret(ctx, dsecret)).To(Succeed())
		adopted := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: managedName, Namespace: ns}, adopted)).To(Succeed())

		stub.pollUnavailable = true
		for resync := 0; resync < 4; resync++ {
			Expect(rec.UpdateSecret(ctx, dsecret)).To(Succeed())
		}

		Expect(atomic.LoadInt32(&stub.v3Downloads)).To(Equal(int32(1)), "only the first fallback may download in full")
		Expect(atomic.LoadInt32(&stub.v3NotModified)).To(Equal(int32(3)), "later fallbacks must send the remembered v3 ETag")
		managed := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: managedName, Namespace: ns}, managed)).To(Succeed())
		Expect(managed.ResourceVersion).To(Equal(adopted.ResourceVersion), "an unchanged managed secret must not be rewritten")
	})

	// --- A hand edit to a secret v3 wrote. The version annotation is then the server's own
	// ETag, so sending it as If-None-Match gets a 304 and the edit stays. Once the operator
	// has the secret on record and finds it changed, it must send no If-None-Match. ---

	// tamperWithManagedSecret edits the managed secret's data and leaves its annotations alone.
	tamperWithManagedSecret := func() {
		managed := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: managedName, Namespace: ns}, managed)).To(Succeed())
		Expect(managed.Annotations[kubeSecretVersionAnnotation]).To(Equal(stub.v3ETag), "the secret must carry the v3 ETag for this test to mean anything")
		managed.Data["HELLO"] = []byte("tampered")
		Expect(k8sClient.Update(ctx, managed)).To(Succeed())
	}

	expectManagedSecretRepaired := func() {
		managed := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: managedName, Namespace: ns}, managed)).To(Succeed())
		Expect(managed.Data).To(HaveKeyWithValue("HELLO", []byte("world")), "a hand-edited managed secret must be repaired")
	}

	It("repairs a hand-edited managed secret when the first sync went through v3", func() {
		// A server without v4 answers 404, so v3 writes the secret.
		stub.v4DownloadStatus = http.StatusNotFound
		Expect(rec.UpdateSecret(ctx, dsecret)).To(Succeed())

		tamperWithManagedSecret()
		Expect(rec.UpdateSecret(ctx, dsecret)).To(Succeed())

		expectManagedSecretRepaired()
	})

	It("repairs a hand-edited managed secret after a restart and a v3 not-modified", func() {
		stub.v4DownloadStatus = http.StatusNotFound
		Expect(rec.UpdateSecret(ctx, dsecret)).To(Succeed())

		// A restarted operator has nothing on record. Its first v3 request sends the version
		// annotation, as main does, so the restart costs no full download. The 304 puts the
		// secret on record.
		restarted := &DopplerSecretReconciler{Client: k8sClient, Log: ctrllog.Log, Scheme: k8sClient.Scheme(), PollStates: newPollStates()}
		fullDownloadsBefore := atomic.LoadInt32(&stub.v3Downloads)
		Expect(restarted.UpdateSecret(ctx, dsecret)).To(Succeed())
		Expect(atomic.LoadInt32(&stub.v3Downloads)).To(Equal(fullDownloadsBefore), "a restart must not turn into a full v3 download")
		Expect(atomic.LoadInt32(&stub.v3NotModified)).To(Equal(int32(1)))

		tamperWithManagedSecret()
		Expect(restarted.UpdateSecret(ctx, dsecret)).To(Succeed())

		expectManagedSecretRepaired()
	})

	// A poll etag is only trusted for a secret that a v4 download wrote or verified.
	It("downloads through v4 instead of polling in the cycle after a v3 write", func() {
		Expect(rec.UpdateSecret(ctx, dsecret)).To(Succeed())

		// The poll is down and the secrets change, so v3 writes the managed secret.
		stub.pollUnavailable = true
		stub.secretsPayload = map[string]string{"HELLO": "planet", "DOPPLER_PROJECT": "proj", "DOPPLER_CONFIG": "cfg"}
		stub.v3ETag = "v3-etag-2"
		Expect(rec.UpdateSecret(ctx, dsecret)).To(Succeed())
		managed := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: managedName, Namespace: ns}, managed)).To(Succeed())
		Expect(managed.Data).To(HaveKeyWithValue("HELLO", []byte("planet")))
		Expect(managed.Annotations[kubeSecretVersionAnnotation]).To(Equal("v3-etag-2"))

		// The poll is back, and would call the etag of the earlier v4 download current.
		stub.pollUnavailable = false
		stub.pollStatus = "current"
		pollsBefore := atomic.LoadInt32(&stub.pollRequests)
		downloadsBefore := atomic.LoadInt32(&stub.v4Downloads)
		Expect(rec.UpdateSecret(ctx, dsecret)).To(Succeed())

		Expect(atomic.LoadInt32(&stub.pollRequests)).To(Equal(pollsBefore), "an earlier v4 download's etag must not be trusted for a secret v3 wrote")
		Expect(atomic.LoadInt32(&stub.v4Downloads)).To(Equal(downloadsBefore+1), "the cycle after a v3 write must download through v4")
	})

	It("downloads in full on v3 when the managed secret changed since its ETag was remembered", func() {
		Expect(rec.UpdateSecret(ctx, dsecret)).To(Succeed())
		// The poll and the v4 download are both down, so only v3 can sync.
		stub.pollUnavailable = true
		stub.v4DownloadStatus = http.StatusServiceUnavailable
		Expect(rec.UpdateSecret(ctx, dsecret)).To(Succeed())
		Expect(atomic.LoadInt32(&stub.v3Downloads)).To(Equal(int32(1)))

		// Someone puts other data into the managed secret. The remembered ETag describes
		// the secret as it was, so sending it would get a 304 and leave the edit in place.
		managed := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: managedName, Namespace: ns}, managed)).To(Succeed())
		managed.Data["HELLO"] = []byte("tampered")
		Expect(k8sClient.Update(ctx, managed)).To(Succeed())

		Expect(rec.UpdateSecret(ctx, dsecret)).To(Succeed())

		Expect(atomic.LoadInt32(&stub.v3Downloads)).To(Equal(int32(2)), "a changed managed secret must be downloaded for in full")
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: managedName, Namespace: ns}, managed)).To(Succeed())
		Expect(managed.Data).To(HaveKeyWithValue("HELLO", []byte("world")))
	})

	// --- A poll "current" says the config has not changed since the etag was issued. It says
	// nothing about the managed secret, which someone may have restored from an older copy
	// with the same labels and annotations. The poll can only stand in for a download while
	// the managed secret is still the object, at the resourceVersion, the operator last wrote
	// or compared with a download. ---

	// syncTwoVersions syncs HELLO=world and then HELLO=planet, and returns the managed secret
	// as it was after each.
	syncTwoVersions := func() (*corev1.Secret, *corev1.Secret) {
		Expect(rec.UpdateSecret(ctx, dsecret)).To(Succeed())
		older := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: managedName, Namespace: ns}, older)).To(Succeed())

		stub.pollStatus = "changed"
		stub.secretsPayload = map[string]string{"HELLO": "planet", "DOPPLER_PROJECT": "proj", "DOPPLER_CONFIG": "cfg"}
		Expect(rec.UpdateSecret(ctx, dsecret)).To(Succeed())
		latest := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: managedName, Namespace: ns}, latest)).To(Succeed())
		Expect(latest.Data).To(HaveKeyWithValue("HELLO", []byte("planet")))
		return older, latest
	}

	// expectRestoredSecretReplaced reconciles once with the poll answering "current" and
	// expects a download, not a poll, to put the latest data back.
	expectRestoredSecretReplaced := func() {
		stub.pollStatus = "current"
		pollsBefore := atomic.LoadInt32(&stub.pollRequests)
		downloadsBefore := atomic.LoadInt32(&stub.v4Downloads)

		Expect(rec.UpdateSecret(ctx, dsecret)).To(Succeed())

		Expect(atomic.LoadInt32(&stub.pollRequests)).To(Equal(pollsBefore), "a managed secret changed since the last sync must not be polled")
		Expect(atomic.LoadInt32(&stub.v4Downloads)).To(Equal(downloadsBefore+1), "a managed secret changed since the last sync must be downloaded for")
		managed := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: managedName, Namespace: ns}, managed)).To(Succeed())
		Expect(managed.Data).To(HaveKeyWithValue("HELLO", []byte("planet")), "restored stale data must be replaced")
	}

	It("replaces stale data restored into the managed secret", func() {
		older, latest := syncTwoVersions()

		// Put the older data back, leaving the labels and annotations as they are now.
		latest.Data = older.Data
		Expect(k8sClient.Update(ctx, latest)).To(Succeed())

		expectRestoredSecretReplaced()
	})

	It("replaces a managed secret deleted and restored from an older copy", func() {
		older, latest := syncTwoVersions()

		Expect(k8sClient.Delete(ctx, latest)).To(Succeed())
		restored := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: managedName, Namespace: ns, Labels: latest.Labels, Annotations: latest.Annotations},
			Type:       latest.Type,
			Data:       older.Data,
		}
		Expect(k8sClient.Create(ctx, restored)).To(Succeed())

		expectRestoredSecretReplaced()
	})

	// --- The managed secret is read through a cache, which can lag the operator's own last
	// write. A reconcile that trusted the older copy would take its own write for a change,
	// download, and update with the old resourceVersion, which the API server rejects. ---

	It("reads the managed secret from the API server when the cache lags the operator's own write", func() {
		stale, _ := syncTwoVersions()

		// The cache has not seen the second write yet.
		rec.CachedSecretReader = laggingSecretCache{stale: stale}
		rec.APIReader = k8sClient
		stub.pollStatus = "current"
		pollsBefore := atomic.LoadInt32(&stub.pollRequests)
		downloadsBefore := atomic.LoadInt32(&stub.v4Downloads)

		Expect(rec.UpdateSecret(ctx, dsecret)).To(Succeed(), "a lagging cache must not fail the sync")

		Expect(atomic.LoadInt32(&stub.v4Downloads)).To(Equal(downloadsBefore), "the operator's own write must not be downloaded for again")
		Expect(atomic.LoadInt32(&stub.pollRequests)).To(Equal(pollsBefore+1), "the secret the operator wrote must still be polled for")
	})

	It("writes over the fresh copy when the managed secret changed behind a lagging cache", func() {
		stale, latest := syncTwoVersions()

		// Someone edits the secret, and the cache has seen neither that nor the second write.
		latest.Data["HELLO"] = []byte("tampered")
		Expect(k8sClient.Update(ctx, latest)).To(Succeed())
		rec.CachedSecretReader = laggingSecretCache{stale: stale}
		rec.APIReader = k8sClient
		stub.pollStatus = "current"

		Expect(rec.UpdateSecret(ctx, dsecret)).To(Succeed(), "the update must go against the copy read from the API server")

		managed := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: managedName, Namespace: ns}, managed)).To(Succeed())
		Expect(managed.Data).To(HaveKeyWithValue("HELLO", []byte("planet")))
	})

	// --- Poll state is only valid for the spec and the token it was recorded with. The API
	// server moves metadata.generation on every spec change, and the token secret's
	// resourceVersion on every change to the token. ---

	It("downloads instead of polling after the spec changes", func() {
		Expect(rec.UpdateSecret(ctx, dsecret)).To(Succeed())
		generationBefore := dsecret.Generation

		dsecret.Spec.Config = "another-config"
		Expect(k8sClient.Update(ctx, &dsecret)).To(Succeed())
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: dopplerSecName, Namespace: ns}, &dsecret)).To(Succeed())
		Expect(dsecret.Generation).To(BeNumerically(">", generationBefore), "a spec change must move the generation")

		stub.pollStatus = "current"
		Expect(rec.UpdateSecret(ctx, dsecret)).To(Succeed())

		Expect(atomic.LoadInt32(&stub.pollRequests)).To(BeZero(), "a changed spec must not be polled with the old etag")
		Expect(atomic.LoadInt32(&stub.v4Downloads)).To(Equal(int32(2)))
	})

	It("does not move the generation when only the status changes", func() {
		generationBefore := dsecret.Generation
		rec.SetSecretsSyncReadyCondition(&dsecret, nil)
		Expect(k8sClient.Status().Update(ctx, &dsecret)).To(Succeed())
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: dopplerSecName, Namespace: ns}, &dsecret)).To(Succeed())
		Expect(dsecret.Status.Conditions).ToNot(BeEmpty())
		Expect(dsecret.Generation).To(Equal(generationBefore))
	})

	It("downloads instead of polling after the token secret changes", func() {
		Expect(rec.UpdateSecret(ctx, dsecret)).To(Succeed())

		tokenSecret := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: tokenName, Namespace: ns}, tokenSecret)).To(Succeed())
		tokenSecret.Data["serviceToken"] = []byte("dp.st.rotated")
		Expect(k8sClient.Update(ctx, tokenSecret)).To(Succeed())

		stub.pollStatus = "current"
		Expect(rec.UpdateSecret(ctx, dsecret)).To(Succeed())

		Expect(atomic.LoadInt32(&stub.pollRequests)).To(BeZero(), "a rotated token must not be polled with the old etag")
		Expect(atomic.LoadInt32(&stub.v4Downloads)).To(Equal(int32(2)))
	})

	// --- The operator sets no finalizer, so a deleted DopplerSecret is seen as NotFound, with
	// no UID to go by. Poll state is kept under the namespace and name so that reconcile can
	// drop it, and a recreated object of the same name never inherits the old one's state. ---

	It("drops poll state when the DopplerSecret is deleted without a finalizer", func() {
		GinkgoT().Setenv("POD_NAMESPACE", ns)
		request := ctrl.Request{NamespacedName: types.NamespacedName{Name: dopplerSecName, Namespace: ns}}
		_, err := rec.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())
		Expect(rec.PollStates.m).To(HaveLen(1))

		Expect(k8sClient.Delete(ctx, &dsecret)).To(Succeed())
		_, err = rec.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())

		Expect(rec.PollStates.m).To(BeEmpty(), "a deleted DopplerSecret must not leave poll state behind")
	})

	It("starts over when the DopplerSecret is deleted and recreated between resyncs", func() {
		GinkgoT().Setenv("POD_NAMESPACE", ns)
		request := ctrl.Request{NamespacedName: types.NamespacedName{Name: dopplerSecName, Namespace: ns}}
		_, err := rec.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())
		Expect(rec.PollStates.m).To(HaveLen(1))

		Expect(k8sClient.Delete(ctx, &dsecret)).To(Succeed())
		recreated := secretsv1alpha1.DopplerSecret{
			ObjectMeta: metav1.ObjectMeta{Name: dopplerSecName, Namespace: ns},
			Spec:       dsecret.Spec,
		}
		Expect(k8sClient.Create(ctx, &recreated)).To(Succeed())
		Expect(recreated.UID).ToNot(Equal(dsecret.UID))

		stub.pollStatus = "current"
		pollsBefore := atomic.LoadInt32(&stub.pollRequests)
		downloadsBefore := atomic.LoadInt32(&stub.v4Downloads)
		_, err = rec.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())

		Expect(atomic.LoadInt32(&stub.pollRequests)).To(Equal(pollsBefore), "a recreated DopplerSecret must not poll with the old object's etag")
		Expect(atomic.LoadInt32(&stub.v4Downloads)).To(Equal(downloadsBefore+1), "a recreated DopplerSecret must download")
		Expect(rec.PollStates.m).To(HaveLen(1), "the old object's poll state must be dropped")
	})

	// --- A v4 download whose data matches the managed secret must not rewrite it. A rewrite
	// would only move the last-updated annotation, on every operator restart and every time
	// the poll etag expires. ---

	It("does not rewrite an unchanged managed secret on the first download after a restart", func() {
		Expect(rec.UpdateSecret(ctx, dsecret)).To(Succeed())

		// A restarted operator has no poll state and downloads again.
		counting := &secretWriteCountingClient{Client: k8sClient}
		restarted := &DopplerSecretReconciler{Client: counting, Log: ctrllog.Log, Scheme: k8sClient.Scheme(), PollStates: newPollStates()}
		Expect(restarted.UpdateSecret(ctx, dsecret)).To(Succeed())

		Expect(atomic.LoadInt32(&stub.v4Downloads)).To(Equal(int32(2)))
		Expect(atomic.LoadInt32(&counting.secretWrites)).To(BeZero(), "an unchanged managed secret must not be rewritten")
		_, pollEligible := restarted.PollStates.shouldPoll(storedIdentity(restarted, dsecret))
		Expect(pollEligible).To(BeTrue(), "the download must still leave the resource eligible to poll")
	})

	It("does not rewrite the managed secret when the poll reports a change the data does not show", func() {
		Expect(rec.UpdateSecret(ctx, dsecret)).To(Succeed())
		counting := &secretWriteCountingClient{Client: k8sClient}
		rec.Client = counting

		stub.pollStatus = "changed"
		stub.pollETag = "poll-etag-2"
		Expect(rec.UpdateSecret(ctx, dsecret)).To(Succeed())

		Expect(atomic.LoadInt32(&stub.v4Downloads)).To(Equal(int32(2)))
		Expect(atomic.LoadInt32(&counting.secretWrites)).To(BeZero(), "an unchanged managed secret must not be rewritten")
		etag, pollEligible := rec.PollStates.shouldPoll(storedIdentity(rec, dsecret))
		Expect(pollEligible).To(BeTrue())
		Expect(etag).To(Equal("poll-etag-2"), "the next poll must use the etag from the latest download")
	})

	// --- The server leaves out X-Poll-ETag when it cannot store one. Such a download gives
	// nothing to poll against, so it counts as a v4 failure and backs off like one. ---

	It("counts a v4 download without a poll etag as a failure and goes sticky after three", func() {
		stub.omitPollETag = true

		for resync := 0; resync < 4; resync++ {
			Expect(rec.UpdateSecret(ctx, dsecret)).To(Succeed())
		}

		Expect(atomic.LoadInt32(&stub.v4Downloads)).To(Equal(int32(3)), "three downloads without a poll etag must stop the fourth resync trying v4")
		Expect(atomic.LoadInt32(&stub.v3Downloads)+atomic.LoadInt32(&stub.v3NotModified)).To(Equal(int32(4)), "every resync must still sync through v3")
		st, ok := rec.PollStates.get(pollKey(dsecret))
		Expect(ok).To(BeTrue())
		Expect(st.stickyUntil.IsZero()).To(BeFalse(), "three downloads without a poll etag must go sticky")

		managed := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: managedName, Namespace: ns}, managed)).To(Succeed())
		Expect(managed.Data).To(HaveKeyWithValue("HELLO", []byte("world")))
	})

	// --- An empty config. GetKubeSecretData builds an empty map, and the API server hands
	// the stored secret back with no data map at all. The two must compare as equal, or every
	// download gives the secret a new version and reloads its deployments. ---

	// adoptEmptySecret syncs a config with no secrets and returns the managed secret's version.
	adoptEmptySecret := func() string {
		stub.secretsPayload = map[string]string{}
		Expect(rec.UpdateSecret(ctx, dsecret)).To(Succeed())

		managed := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: managedName, Namespace: ns}, managed)).To(Succeed())
		Expect(managed.Data).To(BeEmpty())
		Expect(managed.Annotations[kubeSecretVersionAnnotation]).ToNot(BeEmpty())
		return managed.Annotations[kubeSecretVersionAnnotation]
	}

	managedSecretVersion := func() string {
		managed := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: managedName, Namespace: ns}, managed)).To(Succeed())
		return managed.Annotations[kubeSecretVersionAnnotation]
	}

	It("keeps the version of an empty managed secret across a v4 download", func() {
		versionBefore := adoptEmptySecret()

		stub.pollStatus = "changed"
		Expect(rec.UpdateSecret(ctx, dsecret)).To(Succeed())

		Expect(atomic.LoadInt32(&stub.v4Downloads)).To(Equal(int32(2)))
		Expect(managedSecretVersion()).To(Equal(versionBefore), "an empty secret that is still empty must keep its version")
	})

	It("keeps the version of an empty managed secret across a v3 fallback", func() {
		versionBefore := adoptEmptySecret()

		stub.pollUnavailable = true
		Expect(rec.UpdateSecret(ctx, dsecret)).To(Succeed())

		Expect(atomic.LoadInt32(&stub.v3Downloads)).To(Equal(int32(1)))
		Expect(managedSecretVersion()).To(Equal(versionBefore), "an empty secret that is still empty must keep its version")
	})

	// --- A v4 download that answers anything but 200 has no payload. With a format set, an
	// empty body must not be stored as the secrets file. ---

	for _, status := range []int{http.StatusNoContent, http.StatusNotModified} {
		It(fmt.Sprintf("leaves the managed secret alone when the v4 download answers %d", status), func() {
			dsecret.Spec.Format = "env"
			Expect(k8sClient.Update(ctx, &dsecret)).To(Succeed())
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: dopplerSecName, Namespace: ns}, &dsecret)).To(Succeed())

			Expect(rec.UpdateSecret(ctx, dsecret)).To(Succeed())
			managed := &corev1.Secret{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: managedName, Namespace: ns}, managed)).To(Succeed())
			Expect(managed.Data["DOPPLER_SECRETS_FILE"]).ToNot(BeEmpty())

			stub.pollStatus = "changed"
			stub.v4DownloadStatus = status
			Expect(rec.UpdateSecret(ctx, dsecret)).To(Succeed())

			after := &corev1.Secret{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: managedName, Namespace: ns}, after)).To(Succeed())
			Expect(after.Data).To(Equal(managed.Data), "an unexpected v4 status must not overwrite the secrets file")
			Expect(after.ResourceVersion).To(Equal(managed.ResourceVersion), "an unexpected v4 status must not rewrite the managed secret")
		})
	}

	// --- Drift healing: the v3 flow reloads when the managed secret's labels or custom
	// annotations stop matching the spec. A poll "current" must not skip that heal, and the
	// heal must go through v4 so identical data keeps its version annotation and no
	// deployment reloads. ---

	// adoptWithManagedSecretMetadata gives the spec custom labels and annotations, runs the
	// v4 adoption reconcile, and returns the managed secret it wrote.
	adoptWithManagedSecretMetadata := func() *corev1.Secret {
		dsecret.Spec.ManagedSecretRef.Labels = map[string]string{"team": "payments"}
		dsecret.Spec.ManagedSecretRef.Annotations = map[string]string{"example.com/owner": "payments"}
		Expect(k8sClient.Update(ctx, &dsecret)).To(Succeed())
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: dopplerSecName, Namespace: ns}, &dsecret)).To(Succeed())

		Expect(rec.UpdateSecret(ctx, dsecret)).To(Succeed())
		Expect(atomic.LoadInt32(&stub.v4Downloads)).To(Equal(int32(1)), "adoption should perform exactly one v4 download")
		_, pollEligible := rec.PollStates.shouldPoll(storedIdentity(rec, dsecret))
		Expect(pollEligible).To(BeTrue(), "adoption must leave the resource eligible to poll")

		managed := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: managedName, Namespace: ns}, managed)).To(Succeed())
		Expect(managed.Labels).To(HaveKeyWithValue("team", "payments"))
		Expect(managed.Annotations).To(HaveKeyWithValue("example.com/owner", "payments"))
		Expect(managed.Annotations[kubeSecretVersionAnnotation]).ToNot(BeEmpty())
		return managed
	}

	// reconcileDriftedSecret reconciles once with the poll endpoint answering "current" and
	// returns the managed secret afterwards. It asserts the reconcile skipped the poll and
	// downloaded through v4 instead.
	reconcileDriftedSecret := func() *corev1.Secret {
		stub.pollStatus = "current"
		pollsBefore := atomic.LoadInt32(&stub.pollRequests)
		downloadsBefore := atomic.LoadInt32(&stub.v4Downloads)

		Expect(rec.UpdateSecret(ctx, dsecret)).To(Succeed())

		Expect(atomic.LoadInt32(&stub.pollRequests)).To(Equal(pollsBefore), "a drifted managed secret must not be polled")
		Expect(atomic.LoadInt32(&stub.v4Downloads)).To(Equal(downloadsBefore+1), "a drifted managed secret must be healed by one v4 download")
		Expect(atomic.LoadInt32(&stub.v3Downloads)).To(Equal(int32(0)), "the heal must not go through v3")

		healed := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: managedName, Namespace: ns}, healed)).To(Succeed())
		return healed
	}

	It("heals managed secret labels edited out of band without polling or changing the version", func() {
		managed := adoptWithManagedSecretMetadata()
		versionBefore := managed.Annotations[kubeSecretVersionAnnotation]

		managed.Labels = map[string]string{"team": "someone-else"}
		Expect(k8sClient.Update(ctx, managed)).To(Succeed())

		healed := reconcileDriftedSecret()

		Expect(healed.Labels).To(Equal(GetKubeSecretLabels(dsecret.Spec.ManagedSecretRef.Labels)), "labels must be restored to the spec")
		Expect(healed.Annotations[kubeSecretVersionAnnotation]).To(Equal(versionBefore), "identical data must keep its version annotation")
		Expect(healed.Data).To(Equal(managed.Data))
	})

	It("heals a managed secret custom annotation edited out of band without polling or changing the version", func() {
		managed := adoptWithManagedSecretMetadata()
		versionBefore := managed.Annotations[kubeSecretVersionAnnotation]

		managed.Annotations["example.com/owner"] = "someone-else"
		Expect(k8sClient.Update(ctx, managed)).To(Succeed())

		healed := reconcileDriftedSecret()

		Expect(healed.Annotations).To(HaveKeyWithValue("example.com/owner", "payments"), "custom annotations must be restored to the spec")
		Expect(healed.Annotations[kubeSecretVersionAnnotation]).To(Equal(versionBefore), "identical data must keep its version annotation")
		Expect(healed.Data).To(Equal(managed.Data))
	})

	// --- Finding 2 (Pass 2): after v4 adoption the version annotation is a local random
	// value, not a server ETag. If a subsequent poll outage falls back to v3 for a single
	// cycle, the v3 endpoint never matches that local value via If-None-Match and always
	// responds Modified=true, even when the underlying secret content is unchanged. Without a
	// data-equality guard, UpdateManagedSecret would rewrite the version annotation to the v3
	// ETag on every such transition and fire a spurious deployment reload. ---

	It("does not rewrite the managed secret when a v4-adopted resource falls back to v3 during a poll outage and data is unchanged", func() {
		// First reconcile: v4 adoption downloads secrets and stores a random version.
		Expect(rec.UpdateSecret(ctx, dsecret)).To(Succeed())
		Expect(atomic.LoadInt32(&stub.v4Downloads)).To(Equal(int32(1)))

		managed := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: managedName, Namespace: ns}, managed)).To(Succeed())
		firstResourceVersion := managed.ResourceVersion
		versionBefore := managed.Annotations[kubeSecretVersionAnnotation]
		Expect(versionBefore).ToNot(BeEmpty())

		// Simulate a poll outage: the poll endpoint is unavailable, so reconcilePollFirst
		// falls through to the v3 flow for this cycle. The v3 payload is UNCHANGED.
		stub.pollUnavailable = true

		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: dopplerSecName, Namespace: ns}, &dsecret)).To(Succeed())
		Expect(rec.UpdateSecret(ctx, dsecret)).To(Succeed())

		// The v3 download endpoint was hit (poll was unavailable, so it fell back)...
		Expect(atomic.LoadInt32(&stub.v3Downloads)).To(Equal(int32(1)), "poll outage must fall back to v3")

		// ...but the managed Secret must be untouched: no rewrite, no reload, and the
		// version annotation must remain the original v4 random value (NOT the v3 ETag).
		managedAfter := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: managedName, Namespace: ns}, managedAfter)).To(Succeed())
		Expect(managedAfter.ResourceVersion).To(Equal(firstResourceVersion), "managed secret must not be rewritten when v3 fallback data is unchanged")
		Expect(managedAfter.Annotations[kubeSecretVersionAnnotation]).To(Equal(versionBefore), "version annotation must not be overwritten with the v3 ETag when data is unchanged")
	})

	It("rewrites the managed secret when a v4-adopted resource falls back to v3 during a poll outage and data has changed", func() {
		// First reconcile: v4 adoption downloads secrets and stores a random version.
		Expect(rec.UpdateSecret(ctx, dsecret)).To(Succeed())
		Expect(atomic.LoadInt32(&stub.v4Downloads)).To(Equal(int32(1)))

		managed := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: managedName, Namespace: ns}, managed)).To(Succeed())
		versionBefore := managed.Annotations[kubeSecretVersionAnnotation]
		Expect(versionBefore).ToNot(BeEmpty())

		// Simulate a poll outage AND a real content change on the v3 payload.
		stub.pollUnavailable = true
		stub.secretsPayload = map[string]string{"HELLO": "planet", "DOPPLER_PROJECT": "proj", "DOPPLER_CONFIG": "cfg"}
		stub.v3ETag = "v3-etag-2"

		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: dopplerSecName, Namespace: ns}, &dsecret)).To(Succeed())
		Expect(rec.UpdateSecret(ctx, dsecret)).To(Succeed())

		Expect(atomic.LoadInt32(&stub.v3Downloads)).To(Equal(int32(1)), "poll outage must fall back to v3")

		// The managed Secret MUST be rewritten: new data, and the annotation becomes the v3
		// ETag (so ReconcileDeployment sees a change and a reload fires, as intended when
		// content genuinely changed).
		managedAfter := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: managedName, Namespace: ns}, managedAfter)).To(Succeed())
		Expect(managedAfter.Data).To(HaveKeyWithValue("HELLO", []byte("planet")))
		Expect(managedAfter.Annotations[kubeSecretVersionAnnotation]).To(Equal("v3-etag-2"), "version annotation must become the v3 ETag when data actually changed")
		Expect(managedAfter.Annotations[kubeSecretVersionAnnotation]).ToNot(Equal(versionBefore))
	})

	// --- Poll holds. During an outage the poll service answers 503 or 429 with a Retry-After
	// in seconds, asking the operator to keep the secrets it has rather than fall back to v3,
	// so the outage does not send every operator to the API at once. ---

	// adoptWithClock adopts the resource through v4 with the poll state on a clock the test
	// moves, and returns the managed secret as written.
	adoptWithClock := func(now *time.Time) *corev1.Secret {
		rec.PollStates.nowFn = fixedClock(now)
		rec.PollStates.holdJitterFn = func() time.Duration { return 0 }
		Expect(rec.UpdateSecret(ctx, dsecret)).To(Succeed())
		adopted := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: managedName, Namespace: ns}, adopted)).To(Succeed())
		return adopted
	}

	It("keeps the managed secret on a poll hold without downloading or counting a failure", func() {
		now := time.Unix(1000, 0)
		adopted := adoptWithClock(&now)
		v4DownloadsBefore := atomic.LoadInt32(&stub.v4Downloads)

		// More holds in a row than the failure threshold, each after the last one ended.
		stub.pollRetryAfter = "30"
		for resync := 0; resync < stickyFailureThreshold+1; resync++ {
			Expect(rec.UpdateSecret(ctx, dsecret)).To(Succeed())
			now = now.Add(30 * time.Second)
		}

		Expect(atomic.LoadInt32(&stub.pollRequests)).To(Equal(int32(stickyFailureThreshold+1)), "each resync after a hold ended must poll")
		Expect(atomic.LoadInt32(&stub.v4Downloads)).To(Equal(v4DownloadsBefore), "a hold must not download through v4")
		Expect(atomic.LoadInt32(&stub.v3Downloads)).To(Equal(int32(0)), "a hold must not fall back to v3")
		Expect(atomic.LoadInt32(&stub.v3NotModified)).To(Equal(int32(0)), "a hold must not fall back to v3")
		managed := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: managedName, Namespace: ns}, managed)).To(Succeed())
		Expect(managed.ResourceVersion).To(Equal(adopted.ResourceVersion), "a hold must not rewrite the managed secret")

		st, _ := rec.PollStates.get(pollKey(dsecret))
		Expect(st.failures).To(Equal(0), "holds must not count as failures")
		Expect(st.stickyUntil.IsZero()).To(BeTrue(), "holds must never make the resource sticky")
	})

	It("makes no poll request while a hold is in effect and polls again once it ends", func() {
		now := time.Unix(1000, 0)
		adoptWithClock(&now)

		stub.pollRetryAfter = "120"
		Expect(rec.UpdateSecret(ctx, dsecret)).To(Succeed())
		Expect(atomic.LoadInt32(&stub.pollRequests)).To(Equal(int32(1)))

		// Inside the hold the poll endpoint is not asked at all, even if it has recovered.
		stub.pollRetryAfter = ""
		stub.pollStatus = "current"
		now = now.Add(119 * time.Second)
		Expect(rec.UpdateSecret(ctx, dsecret)).To(Succeed())
		Expect(atomic.LoadInt32(&stub.pollRequests)).To(Equal(int32(1)), "a reconcile inside the hold must not poll")
		Expect(atomic.LoadInt32(&stub.v4Downloads)).To(Equal(int32(1)), "a reconcile inside the hold must not download")
		Expect(atomic.LoadInt32(&stub.v3Downloads)).To(Equal(int32(0)), "a reconcile inside the hold must not fall back to v3")

		// Once the hold ends the resource polls, and a "current" ends the streak.
		now = now.Add(time.Second)
		Expect(rec.UpdateSecret(ctx, dsecret)).To(Succeed())
		Expect(atomic.LoadInt32(&stub.pollRequests)).To(Equal(int32(2)), "the reconcile after the hold ends must poll")
		st, _ := rec.PollStates.get(pollKey(dsecret))
		Expect(st.holdLimit.IsZero()).To(BeTrue(), "a poll \"current\" must clear the hold streak")
		Expect(st.holdUntil.IsZero()).To(BeTrue(), "a poll \"current\" must clear the hold streak")
	})

	It("falls back to v3 once a hold streak reaches its limit, without counting a failure", func() {
		now := time.Unix(1000, 0)
		adopted := adoptWithClock(&now)

		stub.pollRetryAfter = "900"
		Expect(rec.UpdateSecret(ctx, dsecret)).To(Succeed())
		Expect(atomic.LoadInt32(&stub.v3Downloads)).To(Equal(int32(0)))

		now = now.Add(maxHold)
		Expect(rec.UpdateSecret(ctx, dsecret)).To(Succeed())
		Expect(atomic.LoadInt32(&stub.pollRequests)).To(Equal(int32(2)))
		Expect(atomic.LoadInt32(&stub.v3Downloads)).To(Equal(int32(1)), "a hold at the streak limit must fall back to v3")
		managed := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: managedName, Namespace: ns}, managed)).To(Succeed())
		Expect(managed.ResourceVersion).To(Equal(adopted.ResourceVersion), "an unchanged managed secret must not be rewritten")

		st, _ := rec.PollStates.get(pollKey(dsecret))
		Expect(st.failures).To(Equal(0), "the fallback at the streak limit must not count as a failure")
		Expect(st.holdLimit.IsZero()).To(BeTrue(), "the fallback at the streak limit must clear the hold streak")
		Expect(st.holdUntil.IsZero()).To(BeTrue(), "the fallback at the streak limit must clear the hold streak")

		// The next hold starts a fresh streak and keeps the secret again.
		Expect(rec.UpdateSecret(ctx, dsecret)).To(Succeed())
		Expect(atomic.LoadInt32(&stub.pollRequests)).To(Equal(int32(3)))
		Expect(atomic.LoadInt32(&stub.v3Downloads)).To(Equal(int32(1)), "the hold after the fallback must start a fresh streak")
		Expect(atomic.LoadInt32(&stub.v3NotModified)).To(Equal(int32(0)))
		st, _ = rec.PollStates.get(pollKey(dsecret))
		Expect(st.holdLimit).To(Equal(now.Add(maxHold)))
	})

	It("recreates a managed secret deleted while a hold is in effect", func() {
		now := time.Unix(1000, 0)
		adopted := adoptWithClock(&now)

		stub.pollRetryAfter = "600"
		Expect(rec.UpdateSecret(ctx, dsecret)).To(Succeed())
		Expect(k8sClient.Delete(ctx, adopted)).To(Succeed())

		Expect(rec.UpdateSecret(ctx, dsecret)).To(Succeed())

		recreated := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: managedName, Namespace: ns}, recreated)).To(Succeed(), "a hold must not cover a missing managed secret")
		Expect(recreated.Data).To(HaveKeyWithValue("HELLO", []byte("world")))
		Expect(atomic.LoadInt32(&stub.pollRequests)).To(Equal(int32(1)), "the repair downloads without polling")
	})

	// --- 404-vs-501 sticky distinction: a 404 (no such config, or a server without v4) must
	// NOT pin the resource to v3-only sticky mode at once, while a 501 (reserved as the
	// server's signal to stop using v4) must.
	// Both fall through to v3 for the cycle so the reconcile never breaks. ---

	It("does NOT enter v3-only sticky mode when v4 adoption gets a 404 (config not found)", func() {
		stub.v4DownloadStatus = http.StatusNotFound

		Expect(rec.UpdateSecret(ctx, dsecret)).To(Succeed())

		// v4 was attempted (adoption) and 404'd, so this cycle falls through to v3.
		Expect(atomic.LoadInt32(&stub.v4Downloads)).To(Equal(int32(1)), "adoption should attempt one v4 download")
		Expect(atomic.LoadInt32(&stub.v3Downloads)).To(Equal(int32(1)), "404 must fall back to v3 for this cycle")

		// A single 404 records a non-sticky failure: the resource must NOT be sticky and must
		// still be eligible to re-attempt v4 adoption next cycle.
		st, ok := rec.PollStates.get(pollKey(dsecret))
		Expect(ok).To(BeTrue(), "a state entry should exist after a 404 failure")
		Expect(st.stickyUntil.IsZero()).To(BeTrue(), "a single 404 must NOT flip the resource to sticky v3-only mode")
		Expect(rec.PollStates.shouldAttemptAdoption(storedIdentity(rec, dsecret))).To(BeTrue(), "404 must leave the resource eligible to retry v4")
	})

	It("enters v3-only sticky mode when v4 adoption gets a 501", func() {
		stub.v4DownloadStatus = http.StatusNotImplemented

		Expect(rec.UpdateSecret(ctx, dsecret)).To(Succeed())

		// v4 was attempted (adoption) and 501'd, so this cycle falls through to v3.
		Expect(atomic.LoadInt32(&stub.v4Downloads)).To(Equal(int32(1)), "adoption should attempt one v4 download")
		Expect(atomic.LoadInt32(&stub.v3Downloads)).To(Equal(int32(1)), "501 must fall back to v3 for this cycle")

		// A 501 records unsupported: the resource must immediately be sticky (v3-only) and
		// must NOT re-attempt v4 adoption while sticky.
		st, ok := rec.PollStates.get(pollKey(dsecret))
		Expect(ok).To(BeTrue(), "a state entry should exist after a 501")
		Expect(st.stickyUntil.IsZero()).To(BeFalse(), "a 501 must flip the resource to sticky v3-only mode")
		Expect(rec.PollStates.shouldAttemptAdoption(storedIdentity(rec, dsecret))).To(BeFalse(), "501 must exclude the resource from v4 while sticky")
	})
})

// With --max-concurrent-reconciles above 1, reconciles run on several goroutines, so the poll
// state has to exist before the first one starts.
var _ = Describe("Poll state setup", func() {
	It("creates the poll state in SetupWithManager", func() {
		mgr, err := ctrl.NewManager(testEnv.Config, ctrl.Options{
			Scheme:  k8sClient.Scheme(),
			Metrics: metricsserver.Options{BindAddress: "0"},
		})
		Expect(err).NotTo(HaveOccurred())

		rec := &DopplerSecretReconciler{Client: mgr.GetClient(), Log: ctrllog.Log, Scheme: mgr.GetScheme()}
		Expect(rec.PollStates).To(BeNil())
		Expect(rec.SetupWithManager(mgr, 2)).To(Succeed())
		Expect(rec.PollStates).NotTo(BeNil())
	})
})
