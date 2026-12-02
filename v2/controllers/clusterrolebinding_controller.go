package controllers

import (
	"context"
	"maps"
	"slices"

	"github.com/go-logr/logr"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	coilv2 "github.com/cybozu-go/coil/v2/api/v2"
	"github.com/cybozu-go/coil/v2/pkg/constants"
)

// +kubebuilder:rbac:groups=rbac.authorization.k8s.io,resources=clusterrolebindings,verbs=get;list;watch;update;patch
// +kubebuilder:rbac:groups=coil.cybozu.com,resources=egresses,verbs=get;list;watch

// SetupCRBReconciler sets up the reconciler that keeps the Subjects of the
// coil-egress ClusterRoleBinding in sync with the namespaces that have Egresses.
func SetupCRBReconciler(mgr manager.Manager) error {
	r := &crbReconciler{
		Client: mgr.GetClient(),
	}

	return ctrl.NewControllerManagedBy(mgr).
		For(&rbacv1.ClusterRoleBinding{}).
		WithEventFilter(predicate.NewPredicateFuncs(func(object client.Object) bool {
			return object.GetName() == constants.CRBEgress
		})).
		Complete(r)
}

type crbReconciler struct {
	client.Client
}

func (r *crbReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := log.FromContext(ctx)

	if err := reconcileCRB(ctx, r.Client, logger); err != nil {
		logger.Error(err, "failed to reconcile cluster role binding")
		return ctrl.Result{}, err
	}

	return ctrl.Result{}, nil
}

// reconcileCRB sets the Subjects of the coil-egress ClusterRoleBinding to the
// coil-egress ServiceAccounts in the namespaces that have Egresses.
func reconcileCRB(ctx context.Context, cl client.Client, log logr.Logger) error {
	crb := &rbacv1.ClusterRoleBinding{}
	if err := cl.Get(ctx, client.ObjectKey{Name: constants.CRBEgress}, crb); err != nil {
		return err
	}

	egresses := &coilv2.EgressList{}
	if err := cl.List(ctx, egresses); err != nil {
		return err
	}

	nsMap := make(map[string]struct{})
	for _, eg := range egresses.Items {
		nsMap[eg.Namespace] = struct{}{}
	}

	namespaces := slices.Sorted(maps.Keys(nsMap))
	subjects := make([]rbacv1.Subject, len(namespaces))
	for i, n := range namespaces {
		subjects[i] = rbacv1.Subject{
			APIGroup:  "",
			Kind:      "ServiceAccount",
			Name:      constants.SAEgress,
			Namespace: n,
		}
	}

	if equality.Semantic.DeepDerivative(subjects, crb.Subjects) {
		return nil
	}

	log.Info("updating cluster role binding")
	crb.Subjects = subjects
	return cl.Update(ctx, crb)
}
