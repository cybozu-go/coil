package sub

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

type startupInformerCache struct {
	cache.Cache
	register func() error
}

func (c startupInformerCache) GetInformer(context.Context, client.Object, ...cache.InformerGetOption) (cache.Informer, error) {
	return nil, c.register()
}

func TestSetupServiceCIDRCache(t *testing.T) {
	resource := schema.GroupResource{Group: "networking.k8s.io", Resource: "servicecidrs"}
	forbidden := apierrors.NewForbidden(resource, "", errors.New("denied"))
	unserved := apierrors.NewNotFound(resource, "")
	registrationErr := errors.New("informer registration failed")

	for _, tc := range []struct {
		name                          string
		listErr, informerErr, wantErr error
		wantCalls                     []string
	}{
		{
			name:    "forbidden list fails startup",
			listErr: forbidden, wantErr: forbidden, wantCalls: []string{"list"},
		},
		{
			name:    "unserved API fails startup",
			listErr: unserved, wantErr: unserved, wantCalls: []string{"list"},
		},
		{
			name:      "empty list permits startup",
			wantCalls: []string{"list", "informer"},
		},
		{
			name:        "informer registration failure stops startup",
			informerErr: registrationErr, wantErr: registrationErr, wantCalls: []string{"list", "informer"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls []string
			reader := fake.NewClientBuilder().WithScheme(scheme).WithInterceptorFuncs(interceptor.Funcs{
				List: func(ctx context.Context, cl client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
					calls = append(calls, "list")
					if tc.listErr != nil {
						return tc.listErr
					}
					return cl.List(ctx, list, opts...)
				},
			}).Build()
			informerCache := startupInformerCache{register: func() error {
				calls = append(calls, "informer")
				return tc.informerErr
			}}

			err := setupServiceCIDRCache(context.Background(), reader, informerCache)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("setupServiceCIDRCache() error = %v, want %v", err, tc.wantErr)
			}
			if tc.wantErr != nil && tc.listErr != nil && !strings.Contains(err.Error(), "check list/watch permissions on servicecidrs") {
				t.Errorf("list error lacks RBAC hint: %v", err)
			}
			if !slices.Equal(calls, tc.wantCalls) {
				t.Errorf("startup calls = %v, want %v", calls, tc.wantCalls)
			}
		})
	}
}
