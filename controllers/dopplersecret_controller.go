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
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"

	secretsv1alpha1 "github.com/DopplerHQ/kubernetes-operator/api/v1alpha1"
)

// DopplerSecretReconciler reconciles a DopplerSecret object
type DopplerSecretReconciler struct {
	client.Client
	Log    logr.Logger
	Scheme *runtime.Scheme

	// CachedSecretReader reads from a cache holding only managed secrets and opted-in
	// token secrets. Nil when Secret caching is disabled.
	CachedSecretReader client.Reader

	// APIReader bypasses all caches. Used to confirm a cache miss, and to list deployments
	// while the Deployment cache has not synced.
	APIReader client.Reader

	// DeploymentInformers reports whether the cluster-wide Deployment cache has synced. Nil
	// skips the check and always reads the cache.
	DeploymentInformers DeploymentInformers

	// uncachedTokenSecrets records the token secrets the opt-in hint has been logged for.
	uncachedTokenSecrets sync.Map

	// deploymentCacheState records how long the Deployment cache has gone unsynced, so a
	// cache that never syncs is logged once.
	deploymentCacheState deploymentCacheState

	// PollStates holds in-memory poll-first reconcile state keyed by DopplerSecret
	// namespace and name.
	// SetupWithManager creates it. UpdateSecret creates it lazily for callers that skip
	// SetupWithManager, which is only safe from a single goroutine.
	PollStates *pollStates
}

const (
	defaultRequeueDuration = time.Minute
)

//+kubebuilder:rbac:groups=secrets.doppler.com,resources=dopplersecrets,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=secrets.doppler.com,resources=dopplersecrets/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=secrets.doppler.com,resources=dopplersecrets/finalizers,verbs=update

//+kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch;create;update;delete
//+kubebuilder:rbac:groups="",resources=serviceaccounts/token,verbs=create
//+kubebuilder:rbac:groups=apps,resources=deployments,verbs=list;watch;get;update

// Reconcile is part of the main kubernetes reconciliation loop which aims to
// move the current state of the cluster closer to the desired state.
// For more details, check Reconcile and its Result here:
// - https://pkg.go.dev/sigs.k8s.io/controller-runtime@v0.8.3/pkg/reconcile
func (r *DopplerSecretReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := r.Log.WithValues("dopplersecret", req.NamespacedName)

	ownNamespace, namespaceErr := GetOwnNamespace()
	if namespaceErr != nil {
		log.Error(namespaceErr, "Unable to load current namespace")
		return ctrl.Result{
			RequeueAfter: defaultRequeueDuration,
		}, nil
	}

	dopplerSecret := secretsv1alpha1.DopplerSecret{}
	err := r.Client.Get(ctx, req.NamespacedName, &dopplerSecret)
	if err != nil {
		if errors.IsNotFound(err) {
			log.Info("[-] dopplersecret not found, nothing to do")
			// The operator sets no finalizer, so this is how it sees a delete. Drop the poll
			// state kept under the name. evict is a no-op on a nil receiver.
			r.PollStates.evict(req.NamespacedName)
			return ctrl.Result{}, nil
		}
		log.Error(err, "Unable to fetch dopplersecret")
		return ctrl.Result{
			RequeueAfter: defaultRequeueDuration,
		}, nil
	}

	authNamespace := dopplerSecret.Spec.TokenSecretRef.Namespace
	authName := dopplerSecret.Spec.TokenSecretRef.Name

	// If omitted, the default namespace for references is the DopplerSecret's namespace
	if authNamespace == "" {
		authNamespace = dopplerSecret.Namespace
	}
	managedSecretNamespace := dopplerSecret.Spec.ManagedSecretRef.Namespace
	if managedSecretNamespace == "" {
		managedSecretNamespace = dopplerSecret.Namespace
	}

	// Check namespace restrictions
	if ownNamespace == dopplerSecret.Namespace {
		log.Info("Reconciling dopplersecret in operator namespace, references can be in any namespace")
	} else if dopplerSecret.Namespace == authNamespace && dopplerSecret.Namespace == managedSecretNamespace {
		log.Info("Reconciling dopplersecret, all references are in the same namespace")
	} else {
		err := fmt.Errorf("cannot reconcile dopplersecret (%s/%s) in namespace different from operator (%s) "+
			"unless all references [token: (%s/%s), managed: (%s/%s)] are in the dopplersecret's namespace",
			dopplerSecret.Namespace, dopplerSecret.Name, ownNamespace,
			authNamespace, authName, managedSecretNamespace, dopplerSecret.Spec.ManagedSecretRef.Name)
		log.Error(err, "")
		return ctrl.Result{}, nil
	}

	log.Info("Reconciling dopplersecret")

	requeueAfter := defaultRequeueDuration
	if dopplerSecret.Spec.ResyncSeconds != 0 {
		requeueAfter = time.Second * time.Duration(dopplerSecret.Spec.ResyncSeconds)
	}
	log.Info("Requeue duration set", "requeueAfter", requeueAfter)

	if dopplerSecret.GetDeletionTimestamp() != nil {
		log.Info("dopplersecret has been deleted, nothing to do")
		// Something else's finalizer is holding the object. Drop its poll state now.
		r.PollStates.evict(req.NamespacedName)
		return ctrl.Result{}, nil
	}

	err = r.UpdateSecret(ctx, dopplerSecret)
	r.SetSecretsSyncReadyCondition(&dopplerSecret, err)
	if err != nil {
		r.UpdateStatus(ctx, &dopplerSecret)
		log.Error(err, "Unable to update dopplersecret")
		return ctrl.Result{
			RequeueAfter: requeueAfter,
		}, nil
	}

	numDeployments, err := r.ReconcileDeploymentsUsingSecret(ctx, dopplerSecret)
	r.SetDeploymentReloadReadyCondition(&dopplerSecret, numDeployments, err)
	r.UpdateStatus(ctx, &dopplerSecret)
	if err != nil {
		log.Error(err, "Failed to update deployments")
		return ctrl.Result{
			RequeueAfter: requeueAfter,
		}, nil
	}

	log.Info("Finished reconciliation")
	return ctrl.Result{
		RequeueAfter: requeueAfter,
	}, nil
}

// SetupWithManager sets up the controller with the Manager.
func (r *DopplerSecretReconciler) SetupWithManager(mgr ctrl.Manager, maxConcurrentReconciles int) error {
	// Reconciles run concurrently when maxConcurrentReconciles is above 1. Creating the poll
	// state here keeps UpdateSecret's lazy init from racing between them.
	if r.PollStates == nil {
		r.PollStates = newPollStates()
	}
	return ctrl.NewControllerManagedBy(mgr).
		WithOptions(controller.Options{MaxConcurrentReconciles: maxConcurrentReconciles}).
		For(&secretsv1alpha1.DopplerSecret{}).
		Complete(r)
}
