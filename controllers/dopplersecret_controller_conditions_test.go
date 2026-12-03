package controllers

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/go-logr/logr"
	"github.com/go-logr/logr/funcr"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	secretsv1alpha1 "github.com/DopplerHQ/kubernetes-operator/api/v1alpha1"
)

// statusReconciler builds a reconciler over a DopplerSecret that syncs from a stub Doppler API,
// and counts the status writes made through it.
func statusReconciler(t *testing.T, withTokenSecret bool) (*DopplerSecretReconciler, client.Client, *int) {
	t.Helper()
	t.Setenv("POD_NAMESPACE", "doppler-operator-system")

	doppler := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("ETag", "v1")
		_, _ = w.Write([]byte(`{"API_KEY":"value"}`))
	}))
	t.Cleanup(doppler.Close)

	scheme := testScheme(t)
	if err := secretsv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("scheme: %v", err)
	}
	dopplerSecret := &secretsv1alpha1.DopplerSecret{
		ObjectMeta: metav1.ObjectMeta{Name: "ds", Namespace: "app"},
		Spec: secretsv1alpha1.DopplerSecretSpec{
			Host:             doppler.URL,
			TokenSecretRef:   secretsv1alpha1.TokenSecretReference{Name: "token"},
			ManagedSecretRef: secretsv1alpha1.ManagedSecretReference{Name: "creds", Type: string(corev1.SecretTypeOpaque)},
		},
	}
	objects := []client.Object{dopplerSecret}
	if withTokenSecret {
		objects = append(objects, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "token", Namespace: "app"},
			Data:       map[string][]byte{kubeSecretServiceTokenKey: []byte("dp.st.test")},
		})
	}

	writes := 0
	api := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(objects...).WithStatusSubresource(dopplerSecret).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourceUpdate: func(ctx context.Context, c client.Client, subResource string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
				writes++
				return c.SubResource(subResource).Update(ctx, obj, opts...)
			},
		}).Build()
	return &DopplerSecretReconciler{Client: api, Log: logr.Discard()}, api, &writes
}

func reconcileAndGetConditions(t *testing.T, r *DopplerSecretReconciler, api client.Client) []metav1.Condition {
	t.Helper()
	key := client.ObjectKey{Namespace: "app", Name: "ds"}
	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: key}); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	stored := &secretsv1alpha1.DopplerSecret{}
	if err := api.Get(context.Background(), key, stored); err != nil {
		t.Fatalf("get: %v", err)
	}
	return stored.Status.Conditions
}

// Reconcile must write status once. A second write's watch event can start the next reconcile
// before the cache has the second write, and that reconcile's write then conflicts.
func TestReconcileWritesStatusOnce(t *testing.T) {
	r, api, writes := statusReconciler(t, true)

	conditions := reconcileAndGetConditions(t, r, api)

	if *writes != 1 {
		t.Errorf("expected 1 status write, got %d", *writes)
	}
	if !meta.IsStatusConditionTrue(conditions, "secrets.doppler.com/SecretSyncReady") ||
		!meta.IsStatusConditionTrue(conditions, "secrets.doppler.com/DeploymentReloadReady") {
		t.Errorf("expected both conditions True, got %+v", conditions)
	}
}

func TestReconcileWritesStatusOnceWhenSyncFails(t *testing.T) {
	r, api, writes := statusReconciler(t, false)

	conditions := reconcileAndGetConditions(t, r, api)

	if *writes != 1 {
		t.Errorf("expected 1 status write, got %d", *writes)
	}
	if !meta.IsStatusConditionFalse(conditions, "secrets.doppler.com/SecretSyncReady") ||
		!meta.IsStatusConditionFalse(conditions, "secrets.doppler.com/DeploymentReloadReady") {
		t.Errorf("expected both conditions False, got %+v", conditions)
	}
}

// The poll path runs inside UpdateSecret, so a reconcile that polls must still write status once.
func TestReconcileWritesStatusOnceOnThePollPath(t *testing.T) {
	for _, pollStatus := range []string{"current", "changed"} {
		t.Run(pollStatus, func(t *testing.T) {
			r, api, writes := statusReconciler(t, true)
			stub := newStubDopplerAPI()
			t.Cleanup(stub.Close)

			key := client.ObjectKey{Namespace: "app", Name: "ds"}
			dopplerSecret := &secretsv1alpha1.DopplerSecret{}
			if err := api.Get(context.Background(), key, dopplerSecret); err != nil {
				t.Fatalf("get: %v", err)
			}
			dopplerSecret.Spec.Host = stub.server.URL
			if err := api.Update(context.Background(), dopplerSecret); err != nil {
				t.Fatalf("update: %v", err)
			}

			// The first reconcile downloads through v4 and stores a poll etag.
			reconcileAndGetConditions(t, r, api)
			*writes = 0
			stub.pollStatus = pollStatus

			conditions := reconcileAndGetConditions(t, r, api)

			if polls := atomic.LoadInt32(&stub.pollRequests); polls != 1 {
				t.Fatalf("expected the second reconcile to poll once, got %d polls", polls)
			}
			wantDownloads := int32(1)
			if pollStatus == "changed" {
				wantDownloads = 2
			}
			if downloads := atomic.LoadInt32(&stub.v4Downloads); downloads != wantDownloads {
				t.Errorf("expected %d v4 downloads, got %d", wantDownloads, downloads)
			}
			if v3Downloads := atomic.LoadInt32(&stub.v3Downloads); v3Downloads != 0 {
				t.Errorf("expected no v3 downloads, got %d", v3Downloads)
			}
			if *writes != 1 {
				t.Errorf("expected 1 status write, got %d", *writes)
			}
			if !meta.IsStatusConditionTrue(conditions, "secrets.doppler.com/SecretSyncReady") ||
				!meta.IsStatusConditionTrue(conditions, "secrets.doppler.com/DeploymentReloadReady") {
				t.Errorf("expected both conditions True, got %+v", conditions)
			}
		})
	}
}

// A v4 failure has to say why in the log, or an operator can stay on v3 with no reason given.
// The poll etag is a bearer capability and must never be logged.
func TestV4FailuresLogTheReasonAndNeverThePollETag(t *testing.T) {
	r, api, _ := statusReconciler(t, true)
	var logged []string
	r.Log = funcr.New(func(_, args string) { logged = append(logged, args) }, funcr.Options{})
	stub := newStubDopplerAPI()
	t.Cleanup(stub.Close)

	key := client.ObjectKey{Namespace: "app", Name: "ds"}
	dopplerSecret := &secretsv1alpha1.DopplerSecret{}
	if err := api.Get(context.Background(), key, dopplerSecret); err != nil {
		t.Fatalf("get: %v", err)
	}
	dopplerSecret.Spec.Host = stub.server.URL
	if err := api.Update(context.Background(), dopplerSecret); err != nil {
		t.Fatalf("update: %v", err)
	}

	// The first reconcile downloads through v4 and stores a poll etag.
	reconcileAndGetConditions(t, r, api)

	// The poll answers 503.
	stub.pollUnavailable = true
	reconcileAndGetConditions(t, r, api)

	// The poll reports a change and the download answers 500, then 404.
	stub.pollUnavailable = false
	stub.pollStatus = "changed"
	stub.v4DownloadStatus = http.StatusInternalServerError
	reconcileAndGetConditions(t, r, api)
	stub.v4DownloadStatus = http.StatusNotFound
	reconcileAndGetConditions(t, r, api)

	for _, reason := range []string{"503", "500", "404"} {
		if !slices.ContainsFunc(logged, func(line string) bool {
			return strings.Contains(line, "falling back to v3") && strings.Contains(line, reason)
		}) {
			t.Errorf("expected a v4 failure log line giving the reason %q, got:\n%s", reason, strings.Join(logged, "\n"))
		}
	}
	for _, line := range logged {
		if strings.Contains(line, stub.pollETag) {
			t.Errorf("poll etag logged: %s", line)
		}
	}
}
