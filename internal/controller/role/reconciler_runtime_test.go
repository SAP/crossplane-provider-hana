/*
Copyright 2026 SAP SE or an SAP affiliate company and contributors.
*/

package role

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"

	"github.com/crossplane/crossplane-runtime/v2/pkg/reconciler/managed"
	"github.com/crossplane/crossplane-runtime/v2/pkg/resource"
	rfake "github.com/crossplane/crossplane-runtime/v2/pkg/resource/fake"
	kerrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/SAP/crossplane-provider-hana/apis/admin/v1alpha1"
)

// fakeHANA is an in-memory stand-in for the HANA role catalog.
type fakeHANA struct {
	mu          sync.Mutex
	exists      bool
	privileges  []string
	createCalls int
	// createRoleErr fails CREATE ROLE itself (nothing is created).
	createRoleErr error
	// failAfterGrant creates the role and grants privileges, then fails.
	failAfterGrant error
	// onGrant runs while HANA grants privileges (Create or Update).
	onGrant     func()
	updateCalls int
	// failAfterUpdate applies an Update grant/revoke, then fails.
	failAfterUpdate error
}

func (h *fakeHANA) grant(toAdd, toRemove []string) {
	for _, p := range toAdd {
		if !slices.Contains(h.privileges, p) {
			h.privileges = append(h.privileges, p)
		}
	}
	h.privileges = slices.DeleteFunc(h.privileges, func(p string) bool { return slices.Contains(toRemove, p) })
}

func (h *fakeHANA) client() mockClient {
	return mockClient{
		MockRead: func(context.Context, *v1alpha1.RoleParameters) (*v1alpha1.RoleObservation, error) {
			h.mu.Lock()
			defer h.mu.Unlock()
			if !h.exists {
				return &v1alpha1.RoleObservation{}, nil
			}
			return &v1alpha1.RoleObservation{RoleName: testRoleName, Privileges: slices.Clone(h.privileges)}, nil
		},
		MockCreate: func(_ context.Context, p *v1alpha1.RoleParameters) error {
			h.mu.Lock()
			h.createCalls++
			if h.createRoleErr != nil {
				h.mu.Unlock()
				return h.createRoleErr
			}
			h.exists = true
			h.grant(p.Privileges, nil)
			hook, failErr := h.onGrant, h.failAfterGrant
			h.mu.Unlock()
			if hook != nil {
				hook()
			}
			return failErr
		},
		MockUpdatePrivileges: func(_ context.Context, _ *v1alpha1.RoleParameters, toAdd, toRemove []string) error {
			h.mu.Lock()
			h.updateCalls++
			h.grant(toAdd, toRemove)
			hook, failErr := h.onGrant, h.failAfterUpdate
			h.mu.Unlock()
			if hook != nil {
				hook()
			}
			return failErr
		},
	}
}

type runtimeHarness struct {
	t    *testing.T
	raw  client.Client // direct API access, simulates a concurrent user edit
	kube client.Client // client used by runtime and provider
	r    *managed.Reconciler
	hana *fakeHANA
	key  client.ObjectKey
}

func newRuntimeHarness(t *testing.T, privileges []string, funcs interceptor.Funcs) *runtimeHarness {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := v1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	cr := &v1alpha1.Role{Spec: v1alpha1.RoleSpec{ForProvider: v1alpha1.RoleParameters{
		RoleName: testRoleName, Privileges: privileges, PrivilegeManagementPolicy: laxPolicy,
	}}}
	cr.Name = testRoleName
	raw := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(cr).WithObjects(cr).Build()
	kube := interceptor.NewClient(raw, funcs)
	h := &runtimeHarness{t: t, raw: raw, kube: kube, hana: &fakeHANA{}, key: client.ObjectKeyFromObject(cr)}
	h.r = managed.NewReconciler(&rfake.Manager{Client: kube, Scheme: scheme},
		resource.ManagedKind(v1alpha1.RoleGroupVersionKind),
		managed.WithExternalConnector(managed.ExternalConnectorFn(func(context.Context, resource.Managed) (managed.ExternalClient, error) {
			return &external{client: h.hana.client(), kube: kube, log: &MockLogger{}}, nil
		})),
		managed.WithCreationGracePeriod(0),
	)
	return h
}

func (h *runtimeHarness) reconcile(n int) {
	h.t.Helper()
	for range n {
		// Errors are expected on failure paths; state is asserted afterwards.
		_, _ = h.r.Reconcile(context.Background(), reconcile.Request{NamespacedName: h.key})
	}
}

func (h *runtimeHarness) get() *v1alpha1.Role {
	h.t.Helper()
	cr := &v1alpha1.Role{}
	if err := h.raw.Get(context.Background(), h.key, cr); err != nil {
		h.t.Fatal(err)
	}
	return cr
}

// setSpecPrivileges simulates a user editing spec via the API server.
func (h *runtimeHarness) setSpecPrivileges(privileges []string) {
	h.t.Helper()
	cr := h.get()
	cr.Spec.ForProvider.Privileges = privileges
	if err := h.raw.Update(context.Background(), cr); err != nil {
		h.t.Fatal(err)
	}
}

func (h *runtimeHarness) hanaPrivileges() []string {
	h.hana.mu.Lock()
	defer h.hana.mu.Unlock()
	return slices.Clone(h.hana.privileges)
}

// TestRuntimeCreatePersistsGrantIntent drives the real crossplane-runtime
// reconciler so its critical-annotation Update (which reloads status from the
// API server) runs after Create.
func TestRuntimeCreatePersistsGrantIntent(t *testing.T) {
	cases := map[string]struct {
		failAfterGrant error
		concurrentEdit bool
	}{
		"Success":                         {},
		"PartialFailureAfterGrant":        {failAfterGrant: errors.New("grant roles failed")},
		"ConcurrentSpecEditDuringCreate":  {concurrentEdit: true},
		"ConcurrentEditAndPartialFailure": {failAfterGrant: errors.New("grant roles failed"), concurrentEdit: true},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			h := newRuntimeHarness(t, []string{createAnyPrivilege}, interceptor.Funcs{})
			// An externally granted privilege must survive under lax policy.
			h.hana.privileges = []string{sparqlUpdatePrivilege}
			h.hana.failAfterGrant = tc.failAfterGrant
			if tc.concurrentEdit {
				h.hana.onGrant = func() {
					h.hana.onGrant = nil
					// Bump resourceVersion so the runtime annotation update conflicts and reloads.
					cr := h.get()
					cr.SetLabels(map[string]string{"edited": "true"})
					if err := h.raw.Update(context.Background(), cr); err != nil {
						t.Fatal(err)
					}
				}
			}
			h.reconcile(1)
			if h.hana.createCalls != 1 {
				t.Fatalf("HANA create calls: want 1, got %d", h.hana.createCalls)
			}
			if got := h.get().Status.ManagedPrivileges; !slices.Contains(got, createAnyPrivilege) {
				t.Fatalf("grant intent lost after runtime annotation update: %v", got)
			}
			h.hana.failAfterGrant = nil
			h.setSpecPrivileges(nil)
			h.reconcile(3)
			if got := h.hanaPrivileges(); !slices.Equal(got, []string{sparqlUpdatePrivilege}) {
				t.Fatalf("HANA privileges after spec removal: want only external grant, got %v", got)
			}
			if got := h.get().Status.ManagedPrivileges; slices.Contains(got, createAnyPrivilege) {
				t.Fatalf("revoked privilege still tracked: %v", got)
			}
		})
	}
}

// Repeated failed creation attempts retain one copy of each intended grant.
func TestRuntimeCreateFailuresDoNotDuplicateGrantIntent(t *testing.T) {
	h := newRuntimeHarness(t, []string{createAnyPrivilege}, interceptor.Funcs{})
	h.hana.createRoleErr = errors.New("CREATE ROLE denied")
	h.reconcile(5)
	if h.hana.createCalls != 5 {
		t.Fatalf("expected five create attempts, got %d", h.hana.createCalls)
	}
	if got := h.get().Status.ManagedPrivileges; !slices.Equal(got, []string{createAnyPrivilege}) {
		t.Fatalf("creation retries duplicated grant intent: %v", got)
	}
}

// Failed status persistence prevents HANA side effects and permits later recovery.
func TestRuntimeCreateStatusPersistFailureSkipsHANA(t *testing.T) {
	cases := map[string]error{
		"Conflict":      kerrors.NewConflict(schema.GroupResource{Resource: "roles"}, testRoleName, errors.New("stale")),
		"InternalError": kerrors.NewInternalError(errors.New("etcd unavailable")),
	}
	for name, statusErr := range cases {
		t.Run(name, func(t *testing.T) {
			failNext := true
			var h *runtimeHarness
			h = newRuntimeHarness(t, []string{createAnyPrivilege}, interceptor.Funcs{
				SubResourceUpdate: func(ctx context.Context, c client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
					cr, ok := obj.(*v1alpha1.Role)
					// Fail only the provider's pre-create intent write.
					if failNext && ok && h.hana.createCalls == 0 && len(cr.Status.ManagedPrivileges) > 0 {
						failNext = false
						return statusErr
					}
					return c.SubResource(sub).Update(ctx, obj, opts...)
				},
			})
			h.reconcile(1)
			if h.hana.createCalls != 0 || h.hana.exists {
				t.Fatalf("HANA was touched despite status persistence failure: calls=%d exists=%t", h.hana.createCalls, h.hana.exists)
			}
			h.reconcile(2)
			if h.hana.createCalls != 1 {
				t.Fatalf("HANA create calls after recovery: want 1, got %d", h.hana.createCalls)
			}
			if got := h.get().Status.ManagedPrivileges; !slices.Equal(got, []string{createAnyPrivilege}) {
				t.Fatalf("managed privileges after recovery: %v", got)
			}
		})
	}
}

// TestRuntimeUpdatePersistsGrantIntent covers grants issued by Update on an
// existing role. The runtime's post-Update status write conflicts when spec is
// edited during the grant, so ownership must already be persisted beforehand.
func TestRuntimeUpdatePersistsGrantIntent(t *testing.T) {
	cases := map[string]struct {
		failAfterUpdate error
		concurrentEdit  bool
	}{
		"UpdateGrantSucceeds":              {},
		"PartialFailureAfterGrant":         {failAfterUpdate: errors.New("revoke failed")},
		"ConcurrentSpecRemovalDuringGrant": {concurrentEdit: true},
		"ConcurrentRemovalAndPartialFail":  {failAfterUpdate: errors.New("revoke failed"), concurrentEdit: true},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			h := newRuntimeHarness(t, []string{createAnyPrivilege}, interceptor.Funcs{})
			// Existing role with an externally granted privilege that lax policy must keep.
			h.hana.exists = true
			h.hana.privileges = []string{sparqlUpdatePrivilege}
			h.hana.failAfterUpdate = tc.failAfterUpdate
			if tc.concurrentEdit {
				h.hana.onGrant = func() {
					h.hana.onGrant = nil
					// User removes the privilege while HANA is granting it.
					h.setSpecPrivileges(nil)
				}
			}
			h.reconcile(1)
			if h.hana.updateCalls != 1 {
				t.Fatalf("HANA update calls: want 1, got %d", h.hana.updateCalls)
			}
			if got := h.hanaPrivileges(); !slices.Contains(got, createAnyPrivilege) {
				t.Fatalf("privilege was not granted: %v", got)
			}
			if got := h.get().Status.ManagedPrivileges; !slices.Equal(got, []string{createAnyPrivilege}) {
				t.Fatalf("grant intent not persisted after Update: %v", got)
			}
			h.hana.failAfterUpdate = nil
			if !tc.concurrentEdit {
				h.setSpecPrivileges(nil)
			}
			h.reconcile(3)
			if got := h.hanaPrivileges(); !slices.Equal(got, []string{sparqlUpdatePrivilege}) {
				t.Fatalf("HANA privileges after spec removal: want only external grant, got %v", got)
			}
			if got := h.get().Status.ManagedPrivileges; slices.Contains(got, createAnyPrivilege) {
				t.Fatalf("revoked privilege still tracked: %v", got)
			}
		})
	}
}

// Failed pre-grant status persistence in Update prevents HANA grants; the next
// reconcile retries and records a single ownership entry.
func TestRuntimeUpdateStatusPersistFailureSkipsHANA(t *testing.T) {
	cases := map[string]error{
		"Conflict":      kerrors.NewConflict(schema.GroupResource{Resource: "roles"}, testRoleName, errors.New("stale")),
		"InternalError": kerrors.NewInternalError(errors.New("etcd unavailable")),
	}
	for name, statusErr := range cases {
		t.Run(name, func(t *testing.T) {
			failNext := true
			var h *runtimeHarness
			h = newRuntimeHarness(t, []string{createAnyPrivilege}, interceptor.Funcs{
				SubResourceUpdate: func(ctx context.Context, c client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
					cr, ok := obj.(*v1alpha1.Role)
					// Fail only the provider's pre-grant intent write.
					if failNext && ok && h.hana.updateCalls == 0 && len(cr.Status.ManagedPrivileges) > 0 {
						failNext = false
						return statusErr
					}
					return c.SubResource(sub).Update(ctx, obj, opts...)
				},
			})
			h.hana.exists = true
			h.hana.privileges = []string{sparqlUpdatePrivilege}
			h.reconcile(1)
			if h.hana.updateCalls != 0 || slices.Contains(h.hanaPrivileges(), createAnyPrivilege) {
				t.Fatalf("HANA was touched despite status persistence failure: calls=%d privileges=%v", h.hana.updateCalls, h.hanaPrivileges())
			}
			h.reconcile(2)
			if h.hana.updateCalls != 1 {
				t.Fatalf("HANA update calls after recovery: want 1, got %d", h.hana.updateCalls)
			}
			if got := h.hanaPrivileges(); !slices.Equal(got, []string{sparqlUpdatePrivilege, createAnyPrivilege}) {
				t.Fatalf("HANA privileges after recovery: %v", got)
			}
			if got := h.get().Status.ManagedPrivileges; !slices.Equal(got, []string{createAnyPrivilege}) {
				t.Fatalf("managed privileges after recovery: %v", got)
			}
		})
	}
}
