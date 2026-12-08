/*
Copyright 2021.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controllers

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	stderrors "errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"time"

	"github.com/DopplerHQ/kubernetes-operator/pkg/models"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	secretsv1alpha1 "github.com/DopplerHQ/kubernetes-operator/api/v1alpha1"
	"github.com/DopplerHQ/kubernetes-operator/pkg/api"
	procs "github.com/DopplerHQ/kubernetes-operator/pkg/processors"
)

const (
	kubeSecretVersionAnnotation           = "secrets.doppler.com/version"
	kubeSecretProcessorsVersionAnnotation = "secrets.doppler.com/processor-version"
	kubeSecretFormatVersionAnnotation     = "secrets.doppler.com/format"
	kubeSecretDashboardLinkAnnotaion      = "secrets.doppler.com/dashboard-link"
	kubeSecretManagedByAnnotation         = "secrets.doppler.com/managed-by"
	kubeSecretLastUpdatedAnnotation       = "secrets.doppler.com/last-updated"
	kubeSecretServiceTokenKey             = "serviceToken"

	// Stamped on every managed secret since v0.0.6. The filtered Secret cache selects on it.
	SubtypeLabelKey         = "secrets.doppler.com/subtype"
	ManagedSecretLabelValue = "dopplerSecret"
	// Opts a user-created token secret into the filtered cache. The operator never applies it.
	TokenSecretLabelValue = "dopplerToken"
)

var kubeSecretBuiltInAnnotationKeys = []string{kubeSecretVersionAnnotation, kubeSecretProcessorsVersionAnnotation, kubeSecretFormatVersionAnnotation, kubeSecretDashboardLinkAnnotaion, kubeSecretManagedByAnnotation, kubeSecretLastUpdatedAnnotation}

// GetDashboardLink gets a link to the Doppler dashboard from a list of Doppler secrets
func GetDashboardLink(secrets []models.Secret) string {
	var projectSlug string
	var configSlug string
	for _, secret := range secrets {
		if secret.Name == "DOPPLER_PROJECT" {
			projectSlug = secret.Value
		} else if secret.Name == "DOPPLER_CONFIG" {
			configSlug = secret.Value
		}
	}
	if projectSlug == "" || configSlug == "" {
		return "https://dashboard.doppler.com/workplace"
	}
	return fmt.Sprintf("https://dashboard.doppler.com/workplace/projects/%v/configs/%v", projectSlug, configSlug)
}

// GetReferencedSecret gets a Kubernetes secret from a SecretReference, bypassing the filtered cache
func (r *DopplerSecretReconciler) GetReferencedSecret(ctx context.Context, namespacedName types.NamespacedName) (*corev1.Secret, error) {
	existingKubeSecret := &corev1.Secret{}
	err := r.Client.Get(ctx, namespacedName, existingKubeSecret)
	if err != nil {
		existingKubeSecret = nil
	}
	return existingKubeSecret, err
}

// getCachedSecret reads a secret through the filtered cache when one is configured.
//
// The cache cannot see a secret without our label, such as one a user created and pointed
// a DopplerSecret at for adoption. A miss or any other cache error is confirmed against
// the API server, or the operator would try to Create a secret that already exists. The
// returned bool is true when the cache missed a secret the API server has.
func (r *DopplerSecretReconciler) getCachedSecret(ctx context.Context, namespacedName types.NamespacedName) (*corev1.Secret, bool, error) {
	if r.CachedSecretReader == nil || r.APIReader == nil {
		kubeSecret, err := r.GetReferencedSecret(ctx, namespacedName)
		return kubeSecret, false, err
	}

	kubeSecret := &corev1.Secret{}
	err := r.CachedSecretReader.Get(ctx, namespacedName, kubeSecret)
	if err == nil {
		return kubeSecret, false, nil
	}
	notFound := errors.IsNotFound(err)
	if !notFound {
		r.Log.Error(err, "Secret cache read failed, falling back to the API server",
			"secret", namespacedName.String())
	}
	if err := r.APIReader.Get(ctx, namespacedName, kubeSecret); err != nil {
		return nil, false, err
	}
	return kubeSecret, notFound, nil
}

// GetManagedSecret gets a secret this operator manages, preferring the filtered cache.
func (r *DopplerSecretReconciler) GetManagedSecret(ctx context.Context, namespacedName types.NamespacedName) (*corev1.Secret, error) {
	kubeSecret, _, err := r.getCachedSecret(ctx, namespacedName)
	return kubeSecret, err
}

// GetTokenSecret gets a token secret a DopplerSecret references. Token secrets belong to
// the user, so one is cached only if the user has labelled it, and is never written to.
func (r *DopplerSecretReconciler) GetTokenSecret(ctx context.Context, namespacedName types.NamespacedName) (*corev1.Secret, error) {
	kubeSecret, missedCache, err := r.getCachedSecret(ctx, namespacedName)
	if missedCache {
		r.logUncachedTokenSecret(namespacedName)
	}
	return kubeSecret, err
}

// logUncachedTokenSecret suggests the opt-in label, once per secret per process.
func (r *DopplerSecretReconciler) logUncachedTokenSecret(namespacedName types.NamespacedName) {
	if _, seen := r.uncachedTokenSecrets.LoadOrStore(namespacedName.String(), struct{}{}); seen {
		return
	}
	r.Log.Info("Token secret is read from the API server on every reconcile. Label it to have the operator cache it instead.",
		"secret", namespacedName.String(),
		"label", SubtypeLabelKey+"="+TokenSecretLabelValue)
}

// GetDopplerToken gets the Doppler Service Token referenced by the DopplerSecret
func (r *DopplerSecretReconciler) GetDopplerToken(ctx context.Context, dopplerSecret secretsv1alpha1.DopplerSecret) (string, error) {
	tokenSecretNamespacedName := types.NamespacedName{
		Name:      dopplerSecret.Spec.TokenSecretRef.Name,
		Namespace: dopplerSecret.Spec.TokenSecretRef.Namespace,
	}
	tokenSecret, err := r.GetReferencedSecret(ctx, tokenSecretNamespacedName)
	if err != nil {
		return "", fmt.Errorf("Failed to fetch token secret reference: %w", err)
	}
	dopplerToken := tokenSecret.Data[kubeSecretServiceTokenKey]
	if dopplerToken == nil {
		return "", fmt.Errorf("Could not find secret key %s.%s", dopplerSecret.Spec.TokenSecretRef.Name, kubeSecretServiceTokenKey)
	}
	return string(dopplerToken), nil
}

// GetKubeSecretData generates Kube secret data from a Doppler API secrets result
func GetKubeSecretData(secretsResult models.SecretsResult, processors secretsv1alpha1.SecretProcessors, includeSecretsByDefault bool) (map[string][]byte, error) {
	kubeSecretData := map[string][]byte{}
	for _, secret := range secretsResult.Secrets {
		// Processors
		processor := processors[secret.Name]
		if processor == nil {
			processor = &secretsv1alpha1.DefaultProcessor
		}

		var secretName string

		if processor.AsName != "" {
			secretName = processor.AsName
		} else if includeSecretsByDefault {
			secretName = secret.Name
		} else {
			// Omit this secret entirely
			continue
		}

		processorFunc := procs.All[processor.Type]
		if processorFunc == nil {
			return nil, fmt.Errorf("Failed to process data with unknown processor: %v", processor.Type)
		}
		data, err := processorFunc(secret.Value)
		if err != nil {
			return nil, fmt.Errorf("Failed to process data: %w", err)
		}

		kubeSecretData[secretName] = data
	}
	return kubeSecretData, nil
}

// GetKubeSecretAnnotations generates Kube annotations from a Doppler API secrets result
func GetKubeSecretAnnotations(secretsResult models.SecretsResult, processorsVersion string, format string, additionalLabels map[string]string, managedBy string) map[string]string {
	annotations := map[string]string{}

	for k, v := range additionalLabels {
		annotations[k] = v
	}

	annotations[kubeSecretVersionAnnotation] = secretsResult.ETag
	annotations[kubeSecretDashboardLinkAnnotaion] = GetDashboardLink(secretsResult.Secrets)
	annotations[kubeSecretManagedByAnnotation] = managedBy
	annotations[kubeSecretLastUpdatedAnnotation] = time.Now().UTC().Format(time.RFC3339)

	if len(processorsVersion) > 0 {
		annotations[kubeSecretProcessorsVersionAnnotation] = processorsVersion
	}

	if len(format) > 0 {
		annotations[kubeSecretFormatVersionAnnotation] = format
	}

	return annotations
}

// GetKubeSecretLabels generates Kube labels from the provided managed secret spec values
func GetKubeSecretLabels(additionalLabels map[string]string) map[string]string {
	labels := map[string]string{}

	for k, v := range additionalLabels {
		labels[k] = v
	}

	labels[SubtypeLabelKey] = ManagedSecretLabelValue

	return labels
}

// GetProcessorsVersion generates the version of given processors using a SHA256 hash
func GetProcessorsVersion(processors secretsv1alpha1.SecretProcessors) (string, error) {
	if len(processors) == 0 {
		return "", nil
	}
	processorsJson, err := json.Marshal(processors)
	if err != nil {
		return "", fmt.Errorf("Failed to marshal processors: %w", err)
	}
	return fmt.Sprintf("%x", sha256.Sum256(processorsJson)), nil
}

// managedSecretData builds the managed secret's data from a Doppler API secrets result.
func managedSecretData(dopplerSecret secretsv1alpha1.DopplerSecret, secretsResult models.SecretsResult) (map[string][]byte, error) {
	var includeSecretsByDefault bool
	if dopplerSecret.Spec.ManagedSecretRef.Type == string(corev1.SecretTypeOpaque) {
		includeSecretsByDefault = true
	}
	return GetKubeSecretData(secretsResult, dopplerSecret.Spec.Processors, includeSecretsByDefault)
}

// CreateManagedSecret creates a managed Kubernetes secret holding secretData, which the caller
// built with managedSecretData. It returns the secret as the API server stored it.
func (r *DopplerSecretReconciler) CreateManagedSecret(ctx context.Context, dopplerSecret secretsv1alpha1.DopplerSecret, secretsResult models.SecretsResult, secretData map[string][]byte) (*corev1.Secret, error) {
	processorsVersion, versErr := GetProcessorsVersion(dopplerSecret.Spec.Processors)
	if versErr != nil {
		return nil, fmt.Errorf("Failed to compute processors version: %w", versErr)
	}
	newKubeSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:        dopplerSecret.Spec.ManagedSecretRef.Name,
			Namespace:   dopplerSecret.Spec.ManagedSecretRef.Namespace,
			Annotations: GetKubeSecretAnnotations(secretsResult, processorsVersion, dopplerSecret.Spec.Format, dopplerSecret.Spec.ManagedSecretRef.Annotations, dopplerSecret.GetNamespacedName()),
			Labels:      GetKubeSecretLabels(dopplerSecret.Spec.ManagedSecretRef.Labels),
		},
		Type: corev1.SecretType(dopplerSecret.Spec.ManagedSecretRef.Type),
		Data: secretData,
	}
	err := r.Client.Create(ctx, newKubeSecret)
	if err != nil {
		return nil, fmt.Errorf("Failed to create Kubernetes secret: %w", err)
	}
	r.Log.Info("[/] Successfully created new Kubernetes secret")
	return newKubeSecret, nil
}

// UpdateManagedSecret updates a managed Kubernetes secret to hold secretData, which the caller
// built with managedSecretData. It returns the secret as the API server stored it.
func (r *DopplerSecretReconciler) UpdateManagedSecret(ctx context.Context, secret corev1.Secret, dopplerSecret secretsv1alpha1.DopplerSecret, secretsResult models.SecretsResult, secretData map[string][]byte) (*corev1.Secret, error) {
	processorsVersion, procsVersErr := GetProcessorsVersion(dopplerSecret.Spec.Processors)
	if procsVersErr != nil {
		return nil, fmt.Errorf("Failed to compute processors version: %w", procsVersErr)
	}
	secret.Data = secretData
	secret.ObjectMeta.Annotations = GetKubeSecretAnnotations(secretsResult, processorsVersion, dopplerSecret.Spec.Format, dopplerSecret.Spec.ManagedSecretRef.Annotations, dopplerSecret.GetNamespacedName())
	secret.ObjectMeta.Labels = GetKubeSecretLabels((dopplerSecret.Spec.ManagedSecretRef.Labels))
	err := r.Client.Update(ctx, &secret)
	if err != nil {
		return nil, fmt.Errorf("Failed to update Kubernetes secret: %w", err)
	}
	r.Log.Info("[/] Successfully updated existing Kubernetes secret")
	return &secret, nil
}

// confirmManagedSecret returns the managed secret to reconcile against, given the copy read
// through the cache. The cache can lag the operator's own last write. A reconcile that
// trusted the older copy would take that write for a change made by someone else, download,
// and update with the old resourceVersion, which the API server rejects with a conflict. So
// when the cached copy is not the object and resourceVersion on record, the secret is read
// once from the API server, and that copy is used from then on. A copy that still differs
// from the record really has changed.
func (r *DopplerSecretReconciler) confirmManagedSecret(ctx context.Context, id pollIdentity, namespacedName types.NamespacedName, cached *corev1.Secret) (*corev1.Secret, error) {
	// Without a cache every read is already from the API server, as is a miss with one.
	if cached == nil || r.CachedSecretReader == nil || r.APIReader == nil {
		return cached, nil
	}
	if !r.PollStates.managedSecretChanged(id, cached) {
		return cached, nil
	}
	fresh := &corev1.Secret{}
	if err := r.APIReader.Get(ctx, namespacedName, fresh); err != nil {
		if errors.IsNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	return fresh, nil
}

// UpdateSecret updates a Kubernetes secret using the configuration specified in a DopplerSecret
func (r *DopplerSecretReconciler) UpdateSecret(ctx context.Context, dopplerSecret secretsv1alpha1.DopplerSecret) error {
	log := r.Log.WithValues("dopplersecret", dopplerSecret.GetNamespacedName(), "verifyTLS", dopplerSecret.Spec.VerifyTLS, "host", dopplerSecret.Spec.Host)
	if dopplerSecret.Spec.ManagedSecretRef.Namespace == "" {
		dopplerSecret.Spec.ManagedSecretRef.Namespace = dopplerSecret.Namespace
	}

	// Handle namespace defaults
	if dopplerSecret.Spec.TokenSecretRef.Namespace == "" {
		dopplerSecret.Spec.TokenSecretRef.Namespace = dopplerSecret.Namespace
	}

	authProvider, err := r.getAuthProvider(ctx, &dopplerSecret)
	if err != nil {
		return fmt.Errorf("Failed to get auth provider: %w", err)
	}

	apiContext, tokenSecretResourceVersion, err := authProvider.GetAPIContext(ctx)
	if err != nil {
		return fmt.Errorf("Failed to get API context: %w", err)
	}

	if r.PollStates == nil {
		r.PollStates = newPollStates()
	}
	// Poll state is only valid for the spec and the token it was recorded with. The spec is
	// covered by the generation. The token Secret's ResourceVersion covers an in-place
	// credential rotation (same Secret name/namespace, new value), which must not leave an
	// old poll etag trusted against a new credential. tokenSecretResourceVersion comes from
	// authProvider.GetAPIContext above — the SAME read that produced apiContext's token —
	// rather than a second, independently-timed GET of the token Secret. A rotation landing
	// between two separate reads could otherwise pair a token fetched under the OLD credential
	// with an RV fetched under the NEW one (or vice versa). OIDC with the identity in the spec
	// has no token Secret, and its ResourceVersion is empty.
	pollID := pollIdentity{
		key:           types.NamespacedName{Namespace: dopplerSecret.Namespace, Name: dopplerSecret.Name},
		uid:           dopplerSecret.GetUID(),
		generation:    dopplerSecret.GetGeneration(),
		tokenSecretRV: tokenSecretResourceVersion,
	}

	managedSecretNamespacedName := types.NamespacedName{
		Name:      dopplerSecret.Spec.ManagedSecretRef.Name,
		Namespace: dopplerSecret.Spec.ManagedSecretRef.Namespace,
	}
	existingKubeSecret, err := r.GetManagedSecret(ctx, managedSecretNamespacedName)
	if err != nil && !errors.IsNotFound(err) {
		return fmt.Errorf("Failed to fetch managed secret reference: %w", err)
	}
	existingKubeSecret, err = r.confirmManagedSecret(ctx, pollID, managedSecretNamespacedName, existingKubeSecret)
	if err != nil {
		return fmt.Errorf("Failed to fetch managed secret reference: %w", err)
	}
	if existingKubeSecret != nil && existingKubeSecret.Type != corev1.SecretType(dopplerSecret.Spec.ManagedSecretRef.Type) {
		return fmt.Errorf("Cannot change existing managed secret type from %v to %v. Delete the managed secret and re-apply the DopplerSecret.", existingKubeSecret.Type, dopplerSecret.Spec.ManagedSecretRef.Type)
	}

	currentProcessorsVersion, err := GetProcessorsVersion(dopplerSecret.Spec.Processors)
	if err != nil {
		return fmt.Errorf("Failed to compute processors version: %w", err)
	}

	log.Info("Fetching Doppler secrets")
	secretVersion := ""

	// Secret processors
	processorsVersion := ""
	formatVersion := ""
	existingLabels := map[string]string{}
	existingCustomAnnotations := map[string]string{}
	if existingKubeSecret != nil {
		secretVersion = existingKubeSecret.Annotations[kubeSecretVersionAnnotation]
		processorsVersion = existingKubeSecret.Annotations[kubeSecretProcessorsVersionAnnotation]
		formatVersion = existingKubeSecret.Annotations[kubeSecretFormatVersionAnnotation]
		existingLabels = existingKubeSecret.Labels
		// We can't predict the new annotations because it includes the latest secret version.
		// Instead, we'll just compare the custom (non-builtin) annotations on the secret against the spec.
		for k, v := range existingKubeSecret.Annotations {
			if !slices.Contains(kubeSecretBuiltInAnnotationKeys, k) {
				existingCustomAnnotations[k] = v
			}
		}
	}

	changes := []string{}

	// Processors transform secret values so if they've changed, we need to re-fetch the secrets so they can be re-processed.
	if currentProcessorsVersion != processorsVersion {
		changes = append(changes, "processors")
	}

	// The format is computed by the API and it defaults to "json". However, the operator uses the presence of the `format` field
	// to determine whether or not to process the JSON as separate k/v pairs or save the whole payload into a single DOPPLER_SECRETS_FILE secret.
	// If the format changed, we need to re-fetch secrets so we can redetermine this.
	if dopplerSecret.Spec.Format != formatVersion {
		changes = append(changes, "format")
	}

	// If the labels have been changed, we don't technically need to reload the secrets but it's simpler to do.
	if !reflect.DeepEqual(existingLabels, GetKubeSecretLabels(dopplerSecret.Spec.ManagedSecretRef.Labels)) {
		changes = append(changes, "labels")
	}

	customAnnotations := dopplerSecret.Spec.ManagedSecretRef.Annotations
	if customAnnotations == nil {
		// Default to empty for comparison
		customAnnotations = map[string]string{}
	}

	// If the annotations have been changed, we don't technically need to reload the secrets but it's simpler to do.
	if !reflect.DeepEqual(existingCustomAnnotations, customAnnotations) {
		changes = append(changes, "annotations")
	}

	// If any relevant attributes have been changed, set requestedSecretVersion to an empty secret version to reload the secrets.
	requestedSecretVersion := secretVersion
	if len(changes) > 0 {
		log.Info("[/] Attributes have changed, reloading secrets.", "changes", changes)
		requestedSecretVersion = ""
	}

	// Poll-first reconcile: before falling back to the v3 download, try the in-memory
	// poll/adoption path. Any v4 failure (poll or download) must never block reconcile;
	// on failure we fall through to the existing v3 flow below for this cycle.
	if handled, pollErr := r.reconcilePollFirst(ctx, log, *apiContext, dopplerSecret, existingKubeSecret, changes, pollID); handled {
		return pollErr
	}

	// Existing v3 flow. Reached on the sticky and v4-failure paths.
	//
	// The version annotation cannot always serve as If-None-Match here: a secret last written
	// through v4 carries a local version, and a secret whose data is unchanged is not
	// rewritten to carry a new ETag. Either way the server would answer every resync in full.
	// So the ETag of the last v3 download is remembered in memory and sent instead, while the
	// managed secret is still as that download left it.
	//
	// A managed secret that is on record and has changed since gets no If-None-Match at all.
	// The annotation of a secret v3 wrote is the server's own ETag, so sending it after a
	// hand edit to the data would get a 304 and leave the edit in place. With nothing on
	// record, as on the first reconcile after a restart, the annotation is sent as before, so
	// a restart does not turn into a full download of everything.
	if len(changes) == 0 {
		if r.PollStates.managedSecretChanged(pollID, existingKubeSecret) {
			requestedSecretVersion = ""
		} else if rememberedETag := r.PollStates.v3ETag(pollID, existingKubeSecret); rememberedETag != "" {
			requestedSecretVersion = rememberedETag
		}
	}
	secretsResult, apiErr := api.GetSecrets(*apiContext, requestedSecretVersion, dopplerSecret.Spec.Project, dopplerSecret.Spec.Config, dopplerSecret.Spec.NameTransformer, dopplerSecret.Spec.Format, dopplerSecret.Spec.Secrets)
	if apiErr != nil {
		return apiErr
	}
	if !secretsResult.Modified {
		log.Info("[-] Doppler secrets not modified.")
		if existingKubeSecret != nil {
			// The server confirmed the ETag that was sent. Putting the secret on record
			// gives the baseline a later edit is measured against, which is the only one a
			// server without v4 ever provides.
			r.PollStates.recordV3Download(pollID, requestedSecretVersion, existingKubeSecret)
		}
		return nil
	}

	secretData, dataErr := managedSecretData(dopplerSecret, *secretsResult)
	if dataErr != nil {
		return fmt.Errorf("Failed to build Kubernetes secret data: %w", dataErr)
	}

	// Guard against a spurious reload on v4-adoption -> v3-fallback transitions. After v4
	// adoption the version annotation is a local random value (see computeV4VersionAnnotation),
	// not a server-issued ETag. requestedSecretVersion above is sent to the v3 endpoint as
	// If-None-Match, but the server never has a matching ETag for a locally-minted value, so it
	// always responds with Modified=true even when the underlying secret content hasn't
	// actually changed (e.g. a transient poll/download outage that fell back to v3 for a single
	// cycle). Writing here would rewrite the version annotation to the v3 ETag and fire a
	// deployment reload for no real content change. When no other spec-driven change forces a
	// reload (changes is empty), byte-compare the freshly-fetched data against the existing
	// managed Secret's data (same comparison the v4 apply path uses, see
	// computeV4VersionAnnotation) and skip the write entirely when identical: the managed
	// Secret and its annotation are left untouched, so no reload fires. When changes is
	// non-empty (processors/format/labels/annotations changed), always proceed as before, since
	// those cases require rewriting metadata regardless of secret data equality.
	if existingKubeSecret != nil && len(changes) == 0 && secretDataEqual(existingKubeSecret.Data, secretData) {
		log.Info("[-] Doppler secrets unchanged after v3 fallback, skipping write to avoid spurious reload", "oldVersion", secretVersion, "fetchedVersion", secretsResult.ETag)
		r.PollStates.recordV3Download(pollID, secretsResult.ETag, existingKubeSecret)
		return nil
	}

	log.Info("[/] Secrets have been modified", "oldVersion", secretVersion, "newVersion", secretsResult.ETag, "changes", changes)

	var writtenKubeSecret *corev1.Secret
	var writeErr error
	if existingKubeSecret == nil {
		writtenKubeSecret, writeErr = r.CreateManagedSecret(ctx, dopplerSecret, *secretsResult, secretData)
	} else {
		writtenKubeSecret, writeErr = r.UpdateManagedSecret(ctx, *existingKubeSecret, dopplerSecret, *secretsResult, secretData)
	}
	if writeErr != nil {
		return writeErr
	}
	r.PollStates.recordV3Download(pollID, secretsResult.ETag, writtenKubeSecret)
	return nil
}

// secretDataEqual reports whether two managed secret data maps hold the same keys and bytes.
// reflect.DeepEqual tells a nil map from an empty one, which is the difference between the
// empty map GetKubeSecretData builds and the absent one the API server returns.
func secretDataEqual(a map[string][]byte, b map[string][]byte) bool {
	return maps.EqualFunc(a, b, bytes.Equal)
}

// computeV4VersionAnnotation determines the secrets.doppler.com/version annotation value for
// the v4 write path. The v4 download endpoint leaves SecretsResult.ETag empty (only PollETag
// is populated, and PollETag is randomly minted per download and treated elsewhere as a
// capability token, not a content version), so the version written to the managed Secret's
// annotation must be derived here instead.
//
// This intentionally does NOT derive the version from secret content or any auth material
// (contrast the removed computeContentVersion HMAC, which was keyed by apiContext.APIKey: a
// short-lived OIDC-exchanged key rotates independently of secret content, causing spurious
// version churn and deployment reload storms on every token refresh). Instead the newly built
// Secret data is byte-compared against the existing managed Secret's data (already fetched by
// the caller):
//   - identical data (and an existing, non-empty version annotation) -> carry the existing
//     annotation value forward unchanged, so no deployment reload is triggered;
//   - differing data, or no existing Secret, or an empty existing annotation -> mint a fresh
//     random version with crypto/rand, which holds no secret-derived material, so
//     ReconcileDeployment sees a change and reloads.
//
// This is restart-safe (a controller restart naturally re-derives the same "unchanged"
// outcome by comparing against the persisted Kubernetes Secret) and auth-method-independent.
func computeV4VersionAnnotation(existingKubeSecret *corev1.Secret, newData map[string][]byte) string {
	if existingKubeSecret != nil {
		existingVersion := existingKubeSecret.Annotations[kubeSecretVersionAnnotation]
		if existingVersion != "" && secretDataEqual(existingKubeSecret.Data, newData) {
			return existingVersion
		}
	}
	return rand.Text()
}

// reconcilePollFirst runs the poll-first / v4-adoption logic. It returns handled=true when
// it has fully resolved this reconcile cycle (either by returning early on a poll "current"
// or hold, or by writing the managed secret from a v4 download); handled=false means the caller must
// fall through to the existing v3 flow. Any v4 failure results in handled=false so reconcile
// never breaks while v3 still works.
func (r *DopplerSecretReconciler) reconcilePollFirst(ctx context.Context, log logr.Logger, apiContext api.APIContext, dopplerSecret secretsv1alpha1.DopplerSecret, existingKubeSecret *corev1.Secret, changes []string, id pollIdentity) (bool, error) {
	if etag, ok := r.PollStates.shouldPoll(id); ok {
		// A poll "current" says the config has not changed since the etag was issued. That
		// can only stand in for a download while the managed secret is still the object, at
		// the resourceVersion, the operator last wrote or compared with a download. A
		// missing, replaced, restored or edited secret is downloaded for instead: any
		// out-of-band change moves the resourceVersion, including drift in the labels and
		// annotations the spec sets. The download goes through v4 rather than the v3 flow,
		// because computeV4VersionAnnotation keeps the version annotation when the data is
		// identical, so the secret is put right without reloading deployments.
		if r.PollStates.managedSecretVerified(id, existingKubeSecret) {
			// While a poll hold is in effect the poll service has asked for no requests, and
			// the verified secret is kept as it is.
			if r.PollStates.held(id) {
				log.Info("[-] Poll hold in effect, keeping the managed secret without polling")
				return true, nil
			}
			return r.reconcilePoll(ctx, log, apiContext, dopplerSecret, existingKubeSecret, changes, id, etag)
		}
		log.Info("[/] Managed secret is missing or has changed since the last sync, downloading via v4 instead of polling", "changes", changes)
		return r.downloadV4AndApply(ctx, log, apiContext, dopplerSecret, existingKubeSecret, changes, id)
	}

	// Attempt v4 adoption when eligible: no state yet, or a state that has never produced a
	// usable etag, still supports v4, and is past any sticky back-off. This retries transient
	// first-adoption failures instead of permanently locking the resource onto v3.
	if r.PollStates.shouldAttemptAdoption(id) {
		return r.downloadV4AndApply(ctx, log, apiContext, dopplerSecret, existingKubeSecret, changes, id)
	}

	// State exists and is sticky: fall through to v3.
	return false, nil
}

// errV4NoPollETag is the logged reason for a v4 download without an X-Poll-ETag header.
var errV4NoPollETag = stderrors.New("the response had no X-Poll-ETag header")

// v4Failed logs why a v4 poll or download failed, counts the failure towards sticky v3 mode,
// and reports the cycle as not handled so the caller falls back to v3. Without the reason in
// the log, a 401, a timeout and a malformed payload all look the same. The poll etag is never
// passed in, and the errors from pkg/api never contain it, so it cannot reach the log.
func (r *DopplerSecretReconciler) v4Failed(log logr.Logger, id pollIdentity, message string, err error) (bool, error) {
	reason := "unknown"
	if err != nil {
		reason = err.Error()
	}
	log.Info("[-] "+message+", falling back to v3 for this cycle", "error", reason)
	if nowSticky := r.PollStates.recordFailure(id); nowSticky {
		log.Info("[-] v4 failures exceeded threshold, entering v3-only sticky mode")
	}
	return false, nil
}

// reconcilePoll consults the v4 poll endpoint for an existing, eligible resource. The etag
// is supplied by the caller (copied out of poll state under the mutex by shouldPoll) so this
// function never dereferences the shared *pollState.
func (r *DopplerSecretReconciler) reconcilePoll(ctx context.Context, log logr.Logger, apiContext api.APIContext, dopplerSecret secretsv1alpha1.DopplerSecret, existingKubeSecret *corev1.Secret, changes []string, id pollIdentity, etag string) (bool, error) {
	pollResult, holdDelay, err := api.PollSecretsChange(apiContext, etag)
	if err != nil || pollResult == api.PollUnavailable {
		return r.v4Failed(log, id, "Poll unavailable", err)
	}

	if pollResult == api.PollHold {
		// The poll service asked to keep the secrets as they are rather than fall back to
		// v3, so its outage does not send every operator to the API at once. A hold is not
		// a failure and never counts towards sticky mode. Once a streak of holds has run
		// for maxHold, the next one is refused and v3 refreshes the secret for this cycle.
		if r.PollStates.recordHold(id, holdDelay) {
			log.Info("[-] Poll service asked to hold, keeping the managed secret", "retryAfter", holdDelay.String())
			return true, nil
		}
		log.Info("[-] Poll hold has lasted the maximum, falling back to v3 for this cycle", "maxHold", maxHold.String())
		return false, nil
	}

	if pollResult == api.PollCurrent {
		log.Info("[-] Poll reports secrets current, skipping fetch")
		// A "current" result is a healthy poll: clear the consecutive-failure count so
		// "3 consecutive failures" actually requires consecutiveness rather than
		// accumulating indefinitely across intervening successes.
		r.PollStates.recordPollCurrent(id)
		return true, nil
	}

	// PollChanged: download via v4 and apply.
	return r.downloadV4AndApply(ctx, log, apiContext, dopplerSecret, existingKubeSecret, changes, id)
}

// downloadV4AndApply downloads secrets via v4 and writes the managed secret using the exact
// same create/update path as the v3 flow, unless the managed secret already holds the same
// data and matches the spec (changes is empty). On a clean success it records fresh poll state.
// On 501, which the design reserves as the server's signal to stop using v4, it goes sticky at
// once and returns handled=false. On a 404 (no such config, or a server without v4), a
// download without a poll etag, or any other error it counts a failure and returns
// handled=false, so the resource retries v4 next cycle and goes sticky after three in a row.
// In all non-success cases the caller falls through to v3 for this cycle.
func (r *DopplerSecretReconciler) downloadV4AndApply(ctx context.Context, log logr.Logger, apiContext api.APIContext, dopplerSecret secretsv1alpha1.DopplerSecret, existingKubeSecret *corev1.Secret, changes []string, id pollIdentity) (bool, error) {
	v4Result, apiErr := api.GetSecretsV4(apiContext, dopplerSecret.Spec.Project, dopplerSecret.Spec.Config, dopplerSecret.Spec.NameTransformer, dopplerSecret.Spec.Format, dopplerSecret.Spec.Secrets)
	if apiErr != nil {
		// A 404 is among these: no such config (v4 never creates one), or a server with v4
		// switched off or predating it. Like any other error it counts as a failure, v3
		// serves this cycle, v4 is retried on the next, and three in a row go sticky.
		return r.v4Failed(log, id, "v4 download failed", apiErr)
	}
	if !v4Result.APISupported {
		log.Info("[-] Server answered 501 to stop v4 use, entering v3-only sticky mode")
		r.PollStates.recordUnsupported(id)
		return false, nil
	}
	secretsResult := v4Result.SecretsResult
	if secretsResult.PollETag == "" {
		// The server leaves out X-Poll-ETag when it cannot store one, so the next resync
		// would have nothing to poll against and would download again. Counting this as a
		// failure lets three in a row back off to v3 like any other v4 failure.
		return r.v4Failed(log, id, "v4 download returned no poll etag", errV4NoPollETag)
	}

	// The v4 download endpoint leaves SecretsResult.ETag empty (only PollETag is populated,
	// and PollETag is randomly minted per download and treated elsewhere as a capability
	// token). GetKubeSecretAnnotations / ReconcileDeployment gate deployment restarts on this
	// annotation changing, so byte-compare the newly-built Secret data against the existing
	// managed Secret's data to decide whether the version annotation should carry forward
	// unchanged or mint a fresh one. See computeV4VersionAnnotation.
	newData, dataErr := managedSecretData(dopplerSecret, *secretsResult)
	if dataErr != nil {
		return r.v4Failed(log, id, "Failed to build Kubernetes secret data from v4 download", dataErr)
	}
	version := computeV4VersionAnnotation(existingKubeSecret, newData)

	// computeV4VersionAnnotation keeps the existing version only when the data is identical.
	// If the metadata matches the spec as well (changes is empty), a write would move nothing
	// but the last-updated annotation, on every operator restart and every time the poll etag
	// expires. A managed secret that has drifted from the spec is still rewritten.
	if existingKubeSecret != nil && len(changes) == 0 && version == existingKubeSecret.Annotations[kubeSecretVersionAnnotation] {
		log.Info("[-] Secrets downloaded via v4 match the managed secret, skipping write")
		r.PollStates.recordSuccess(id, secretsResult.PollETag, existingKubeSecret)
		return true, nil
	}
	secretsResult.ETag = version

	log.Info("[/] Secrets downloaded via v4", "newVersion", secretsResult.ETag)
	var writtenKubeSecret *corev1.Secret
	var writeErr error
	if existingKubeSecret == nil {
		writtenKubeSecret, writeErr = r.CreateManagedSecret(ctx, dopplerSecret, *secretsResult, newData)
	} else {
		writtenKubeSecret, writeErr = r.UpdateManagedSecret(ctx, *existingKubeSecret, dopplerSecret, *secretsResult, newData)
	}
	if writeErr != nil {
		return true, writeErr
	}

	r.PollStates.recordSuccess(id, secretsResult.PollETag, writtenKubeSecret)
	return true, nil
}
