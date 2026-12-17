/*
Copyright 2026 SAP SE or an SAP affiliate company and contributors.
*/

package role

import (
	"context"
	"testing"

	"errors"
	"fmt"

	"github.com/SAP/crossplane-provider-hana/internal/clients/hana/role"
	"github.com/SAP/crossplane-provider-hana/internal/clients/xsql"

	"github.com/SAP/crossplane-provider-hana/apis/admin/v1alpha1"
	apisv1alpha1 "github.com/SAP/crossplane-provider-hana/apis/v1alpha1"

	"github.com/crossplane/crossplane-runtime/v2/pkg/logging"
	"github.com/crossplane/crossplane-runtime/v2/pkg/reconciler/managed"
	"github.com/crossplane/crossplane-runtime/v2/pkg/resource"
	"github.com/crossplane/crossplane-runtime/v2/pkg/test"
	xpv2 "github.com/crossplane/crossplane/apis/v2/core/v2"
	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

const (
	testRoleName          = "DEMO_ROLE"
	createAnyPrivilege    = "CREATE ANY"
	sparqlUpdatePrivilege = "SPARQL UPDATE"
	laxPolicy             = "lax"
)

// MockLogger is a mock implementation of logging.Logger
type MockLogger struct{}

// Debug logs debug messages.
func (l *MockLogger) Debug(_ string, _ ...any) {}

// Info logs info messages.
func (l *MockLogger) Info(_ string, _ ...any) {}

// WithValues returns a logger with the specified key-value pairs.
func (l *MockLogger) WithValues(_ ...any) logging.Logger { return l }

type mockClient struct {
	MockRead             func(ctx context.Context, parameters *v1alpha1.RoleParameters) (observed *v1alpha1.RoleObservation, err error)
	MockCreate           func(ctx context.Context, parameters *v1alpha1.RoleParameters) error
	MockDelete           func(ctx context.Context, parameters *v1alpha1.RoleParameters) error
	MockUpdateLdapGroups func(ctx context.Context, parameters *v1alpha1.RoleParameters, groupsToAdd, groupsToRemove []string) error
	MockUpdatePrivileges func(ctx context.Context, parameters *v1alpha1.RoleParameters, privilegesToGrant, privilegesToRevoke []string) error
	MockUpdateRoles      func(ctx context.Context, parameters *v1alpha1.RoleParameters, rolesToGrant, rolesToRevoke []string) error
	MockUpdateRolegroup  func(ctx context.Context, parameters *v1alpha1.RoleParameters) error
}

func (m mockClient) Read(ctx context.Context, parameters *v1alpha1.RoleParameters) (observed *v1alpha1.RoleObservation, err error) {
	return m.MockRead(ctx, parameters)
}

func (m mockClient) Create(ctx context.Context, parameters *v1alpha1.RoleParameters) error {
	return m.MockCreate(ctx, parameters)
}

func (m mockClient) Delete(ctx context.Context, parameters *v1alpha1.RoleParameters) error {
	return m.MockDelete(ctx, parameters)
}

func (m mockClient) UpdateLdapGroups(ctx context.Context, parameters *v1alpha1.RoleParameters, groupsToAdd, groupsToRemove []string) error {
	if m.MockUpdateLdapGroups != nil {
		return m.MockUpdateLdapGroups(ctx, parameters, groupsToAdd, groupsToRemove)
	}
	return nil
}

func (m mockClient) UpdatePrivileges(ctx context.Context, parameters *v1alpha1.RoleParameters, privilegesToGrant, privilegesToRevoke []string) error {
	if m.MockUpdatePrivileges != nil {
		return m.MockUpdatePrivileges(ctx, parameters, privilegesToGrant, privilegesToRevoke)
	}
	return nil
}

func (m mockClient) UpdateRoles(ctx context.Context, parameters *v1alpha1.RoleParameters, rolesToGrant, rolesToRevoke []string) error {
	if m.MockUpdateRoles != nil {
		return m.MockUpdateRoles(ctx, parameters, rolesToGrant, rolesToRevoke)
	}
	return nil
}

func (m mockClient) UpdateRolegroup(ctx context.Context, parameters *v1alpha1.RoleParameters) error {
	if m.MockUpdateRolegroup != nil {
		return m.MockUpdateRolegroup(ctx, parameters)
	}
	return nil
}

func (m mockClient) GetDefaultSchema() string {
	return "ADMIN"
}

func TestConnect(t *testing.T) {
	errBoom := errors.New("boom")

	type fields struct {
		kube      client.Client
		usage     resource.LegacyTracker
		newClient func(db xsql.DB, username string) role.Client
	}

	type args struct {
		ctx context.Context
		mg  resource.Managed
	}

	cases := map[string]struct {
		reason string
		fields fields
		args   args
		want   error
	}{
		"ErrNotRole": {
			reason: "An error should be returned if the managed resource is not a *Role",
			args: args{
				mg: nil,
			},
			want: errors.New(errNotRole),
		},
		"ErrTrackProviderConfigUsage": {
			reason: "An error should be returned if we can't track our ProviderConfig usage",
			fields: fields{
				usage: resource.LegacyTrackerFn(func(ctx context.Context, mg resource.LegacyManaged) error { return errBoom }), //nolint:staticcheck // Legacy cluster-scoped resources are intentionally preserved.
			},
			args: args{
				mg: &v1alpha1.Role{},
			},
			want: fmt.Errorf(errTrackPCUsage, errBoom),
		},
		"ErrGetProviderConfig": {
			reason: "An error should be returned if we can't get our ProviderConfig",
			fields: fields{
				kube: &test.MockClient{
					MockGet: test.NewMockGetFn(errBoom),
				},
				usage: resource.LegacyTrackerFn(func(ctx context.Context, mg resource.LegacyManaged) error { return nil }), //nolint:staticcheck // Legacy cluster-scoped resources are intentionally preserved.
			},
			args: args{
				mg: &v1alpha1.Role{
					Spec: v1alpha1.RoleSpec{
						ClusterManagedResourceSpec: xpv2.ClusterManagedResourceSpec{
							ProviderConfigReference: &xpv2.Reference{},
						},
					},
				},
			},
			want: fmt.Errorf(errGetPC, errBoom),
		},
		"ErrMissingConnectionSecret": {
			reason: "An error should be returned if our ProviderConfig doesn't specify a connection secret",
			fields: fields{
				kube: &test.MockClient{
					// We call get to populate the Database struct, then again
					// to populate the (empty) ProviderConfig struct, resulting
					// in a ProviderConfig with a nil connection secret.
					MockGet: test.NewMockGetFn(nil),
				},
				usage: resource.LegacyTrackerFn(func(ctx context.Context, mg resource.LegacyManaged) error { return nil }), //nolint:staticcheck // Legacy cluster-scoped resources are intentionally preserved.
			},
			args: args{
				mg: &v1alpha1.Role{
					Spec: v1alpha1.RoleSpec{
						ClusterManagedResourceSpec: xpv2.ClusterManagedResourceSpec{
							ProviderConfigReference: &xpv2.Reference{},
						},
					},
				},
			},
			want: errors.New(errNoSecretRef),
		},
		"ErrGetConnectionSecret": {
			reason: "An error should be returned if we can't get our ProviderConfig's connection secret",
			fields: fields{
				kube: &test.MockClient{
					MockGet: test.NewMockGetFn(nil, func(obj client.Object) error {
						switch o := obj.(type) {
						case *apisv1alpha1.ProviderConfig:
							o.Spec.Credentials.ConnectionSecretRef = &xpv2.SecretReference{}
						case *corev1.Secret:
							return errBoom
						}
						return nil
					}),
				},
				usage: resource.LegacyTrackerFn(func(ctx context.Context, mg resource.LegacyManaged) error { return nil }), //nolint:staticcheck // Legacy cluster-scoped resources are intentionally preserved.
			},
			args: args{
				mg: &v1alpha1.Role{
					Spec: v1alpha1.RoleSpec{
						ClusterManagedResourceSpec: xpv2.ClusterManagedResourceSpec{
							ProviderConfigReference: &xpv2.Reference{},
						},
					},
				},
			},
			want: fmt.Errorf(errGetSecret, errBoom),
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			e := &connector{kube: tc.fields.kube, usage: tc.fields.usage, newClient: tc.fields.newClient}
			_, err := e.Connect(tc.args.ctx, tc.args.mg)
			if diff := cmp.Diff(tc.want, err, test.EquateErrors()); diff != "" {
				t.Errorf("\n%s\ne.Connect(...): -want error, +got error:\n%s\n", tc.reason, diff)
			}
		})
	}
}

func TestObserve(t *testing.T) {
	errBoom := errors.New("boom")

	type fields struct {
		client role.RoleClient
		log    logging.Logger
	}

	type args struct {
		ctx context.Context
		mg  resource.Managed
	}

	type want struct {
		c   managed.ExternalObservation
		err error
		// atProvider, when non-nil, is compared against cr.Status.AtProvider
		// after Observe to verify status is populated from the observed (DB)
		// state rather than from spec.
		atProvider *v1alpha1.RoleObservation
	}

	cases := map[string]struct {
		reason string
		fields fields
		args   args
		want   want
	}{
		"ErrNotRole": {
			reason: "An error should be returned if the managed resource is not a *Role",
			args: args{
				mg: nil,
			},
			want: want{
				err: errors.New(errNotRole),
			},
		},
		"ErrObserve": {
			reason: "Any errors encountered while observing the role should be returned",
			fields: fields{
				client: mockClient{
					MockRead: func(ctx context.Context, parameters *v1alpha1.RoleParameters) (observed *v1alpha1.RoleObservation, err error) {
						return nil, errBoom
					},
				},
				log: &MockLogger{},
			},
			args: args{
				mg: &v1alpha1.Role{
					Spec: v1alpha1.RoleSpec{
						ForProvider: v1alpha1.RoleParameters{
							RoleName: testRoleName,
						},
					},
				},
			},
			want: want{
				err: fmt.Errorf(errSelectRole, errBoom),
			},
		},
		"Success": {
			reason: "No error should be returned when we successfully observe a role",
			fields: fields{
				client: mockClient{
					MockRead: func(ctx context.Context, parameters *v1alpha1.RoleParameters) (observed *v1alpha1.RoleObservation, err error) {
						return &v1alpha1.RoleObservation{
							RoleName: "",
							Schema:   "",
						}, nil
					},
				},
				log: &MockLogger{},
			},
			args: args{
				mg: &v1alpha1.Role{
					Spec: v1alpha1.RoleSpec{
						ForProvider: v1alpha1.RoleParameters{
							RoleName: testRoleName,
						},
					},
				},
			},
			want: want{
				err: nil,
			},
		},
		"SuccessPopulatesAtProviderFromObserved": {
			reason: "status.atProvider must be populated from the observed (DB) state, not from spec",
			fields: fields{
				client: mockClient{
					// Read returns the real observed state: the role exists,
					// has one privilege, and one role granted to it. Note the
					// spec (below) lists NO privileges/roles — this asserts that
					// Observe writes observed values, never spec values.
					MockRead: func(ctx context.Context, parameters *v1alpha1.RoleParameters) (observed *v1alpha1.RoleObservation, err error) {
						return &v1alpha1.RoleObservation{
							RoleName:   testRoleName,
							Schema:     "MY_SCHEMA",
							Privileges: []string{createAnyPrivilege},
							Roles:      []string{`"CONTAINER"."ns::reader"`},
							Rolegroup:  "MY_ROLEGROUP",
						}, nil
					},
				},
				log: &MockLogger{},
			},
			args: args{
				mg: &v1alpha1.Role{
					Spec: v1alpha1.RoleSpec{
						ForProvider: v1alpha1.RoleParameters{
							RoleName: testRoleName,
						},
					},
				},
			},
			want: want{
				err: nil,
				c: managed.ExternalObservation{
					ResourceExists:   true,
					ResourceUpToDate: false,
				},
				atProvider: &v1alpha1.RoleObservation{
					RoleName:   testRoleName,
					Schema:     "MY_SCHEMA",
					Privileges: []string{createAnyPrivilege},
					Roles:      []string{`"CONTAINER"."ns::reader"`},
					Rolegroup:  "MY_ROLEGROUP",
				},
			},
		},
		"PrivilegeRoleOverlapReturnsErrorAndSkipsUpdate": {
			// When a user places a HANA role name under spec.forProvider.privileges,
			// HANA records it in GRANTED_ROLES, not GRANTED_PRIVILEGES. The desired
			// privileges entry can never match the observed (empty) privileges, causing
			// an infinite Update loop. Observe must detect the overlap and return an
			// error so crossplane-runtime records ReconcileError, emits a Warning
			// event, and skips the Update. (Setting the condition inline and returning
			// nil does not work: the runtime overwrites Synced with ReconcileSuccess on
			// a nil-error, up-to-date Observe and emits no event.)
			reason: "Role name in privileges that appears in observed roles must return an error and skip Update",
			fields: fields{
				client: mockClient{
					MockRead: func(ctx context.Context, parameters *v1alpha1.RoleParameters) (observed *v1alpha1.RoleObservation, err error) {
						return &v1alpha1.RoleObservation{
							RoleName:   testRoleName,
							Privileges: []string{},
							Roles:      []string{`"DUMMY_SYSTEM_ROLE_A"`, `"DUMMY_SYSTEM_ROLE_B"`},
						}, nil
					},
				},
				log: &MockLogger{},
			},
			args: args{
				mg: &v1alpha1.Role{
					Spec: v1alpha1.RoleSpec{
						ForProvider: v1alpha1.RoleParameters{
							RoleName:   testRoleName,
							Privileges: []string{"DUMMY_SYSTEM_ROLE_A"},
							Roles:      []string{"DUMMY_SYSTEM_ROLE_B"},
						},
					},
				},
			},
			want: want{
				err: errors.New("privileges contains role name(s) that must be moved to spec.forProvider.roles: [DUMMY_SYSTEM_ROLE_A]"),
				c:   managed.ExternalObservation{},
			},
		},
		"UpToDateWhenSpecUnquotedMatchesQuotedObservation": {
			// Regression lock for the grant-thrash bug: the catalog read returns
			// canonical, quoted identifiers ("MY_ROLE"), but a user writes the spec
			// unquoted (MY_ROLE). Observe normalizes the desired side (as the user
			// controller does) so the two compare equal and the resource reports
			// up-to-date instead of re-granting every reconcile forever.
			reason: "Unquoted spec privileges/roles must compare equal to the quoted observed values (no infinite reconcile)",
			fields: fields{
				client: mockClient{
					MockRead: func(ctx context.Context, parameters *v1alpha1.RoleParameters) (observed *v1alpha1.RoleObservation, err error) {
						return &v1alpha1.RoleObservation{
							RoleName:   testRoleName,
							Schema:     "",
							Privileges: []string{createAnyPrivilege},
							// QueryRoles always emits the quoted canonical form.
							Roles: []string{`"MY_ROLE"`, `"CONTAINER"."ns::reader" WITH ADMIN OPTION`},
						}, nil
					},
				},
				log: &MockLogger{},
			},
			args: args{
				mg: &v1alpha1.Role{
					Spec: v1alpha1.RoleSpec{
						ForProvider: v1alpha1.RoleParameters{
							RoleName:   testRoleName,
							Privileges: []string{createAnyPrivilege},
							// Spec is written unquoted, as a user naturally would.
							Roles: []string{`MY_ROLE`, `"CONTAINER"."ns::reader" WITH ADMIN OPTION`},
						},
					},
				},
			},
			want: want{
				err: nil,
				c: managed.ExternalObservation{
					ResourceExists:   true,
					ResourceUpToDate: true,
				},
			},
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			e := external{client: tc.fields.client, log: tc.fields.log}
			got, err := e.Observe(tc.args.ctx, tc.args.mg)
			if diff := cmp.Diff(tc.want.err, err, test.EquateErrors()); diff != "" {
				t.Errorf("\n%s\ne.Read(...): -want error, +got error:\n%s\n", tc.reason, diff)
			}
			if diff := cmp.Diff(tc.want.c, got); diff != "" {
				t.Errorf("\n%s\ne.Read(...): -want, +got:\n%s\n", tc.reason, diff)
			}
			if tc.want.atProvider != nil {
				cr, _ := tc.args.mg.(*v1alpha1.Role)
				if diff := cmp.Diff(*tc.want.atProvider, cr.Status.AtProvider); diff != "" {
					t.Errorf("\n%s\ne.Observe(...) status.atProvider: -want, +got:\n%s\n", tc.reason, diff)
				}
			}
		})
	}
}

func TestCreateTracksPrivilegeGrantIntent(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run(fmt.Sprintf("fail=%t", fail), func(t *testing.T) {
			cr := &v1alpha1.Role{Spec: v1alpha1.RoleSpec{ForProvider: v1alpha1.RoleParameters{
				RoleName: testRoleName, Privileges: []string{createAnyPrivilege}, PrivilegeManagementPolicy: laxPolicy,
			}}}
			cr.Name = testRoleName
			scheme := runtime.NewScheme()
			if err := v1alpha1.AddToScheme(scheme); err != nil {
				t.Fatal(err)
			}
			kube := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(cr).WithObjects(cr).Build()
			if err := kube.Get(context.Background(), client.ObjectKeyFromObject(cr), cr); err != nil {
				t.Fatal(err)
			}
			database := []string{createAnyPrivilege, sparqlUpdatePrivilege}
			var revoked []string
			e := external{kube: kube, log: &MockLogger{}, client: mockClient{
				MockCreate: func(ctx context.Context, _ *v1alpha1.RoleParameters) error {
					stored := &v1alpha1.Role{}
					if err := kube.Get(ctx, client.ObjectKeyFromObject(cr), stored); err != nil {
						t.Fatal(err)
					}
					if diff := cmp.Diff([]string{createAnyPrivilege}, stored.Status.ManagedPrivileges); diff != "" {
						t.Fatalf("persisted intent before HANA grant (-want +got): %s", diff)
					}
					if fail {
						return errors.New("role grant failed after privilege grant")
					}
					return nil
				},
				MockRead: func(context.Context, *v1alpha1.RoleParameters) (*v1alpha1.RoleObservation, error) {
					return &v1alpha1.RoleObservation{RoleName: testRoleName, Privileges: database}, nil
				},
				MockUpdatePrivileges: func(_ context.Context, _ *v1alpha1.RoleParameters, _, toRevoke []string) error {
					revoked = toRevoke
					return nil
				},
			}}
			_, err := e.Create(context.Background(), cr)
			if (err != nil) != fail {
				t.Fatalf("unexpected Create error: %v", err)
			}
			// Simulate runtime reloading status during its annotation update.
			if err := kube.Get(context.Background(), client.ObjectKeyFromObject(cr), cr); err != nil {
				t.Fatal(err)
			}
			cr = cr.DeepCopy()
			cr.Spec.ForProvider.Privileges = nil
			obs, err := e.Observe(context.Background(), cr)
			if err != nil || obs.ResourceUpToDate {
				t.Fatalf("removed grant was not detected: observation=%v, error=%v", obs, err)
			}
			if _, err := e.Update(context.Background(), cr); err != nil {
				t.Fatal(err)
			}
			if diff := cmp.Diff([]string{createAnyPrivilege}, revoked); diff != "" {
				t.Fatalf("revoked privileges (-want +got): %s", diff)
			}
		})
	}
}

func TestCreate(t *testing.T) {
	errBoom := errors.New("boom")

	type fields struct {
		client role.RoleClient
		log    logging.Logger
	}

	type args struct {
		ctx context.Context
		mg  resource.Managed
	}

	type want struct {
		c   managed.ExternalCreation
		err error
	}

	cases := map[string]struct {
		reason string
		fields fields
		args   args
		want   want
	}{
		"ErrNotRole": {
			reason: "An error should be returned if the managed resource is not a *Role",
			args: args{
				mg: nil,
			},
			want: want{
				err: errors.New(errNotRole),
			},
		},
		"ErrCreate": {
			reason: "Any errors encountered while creating the role should be returned",
			fields: fields{
				client: mockClient{
					MockCreate: func(ctx context.Context, parameters *v1alpha1.RoleParameters) error {
						return errBoom
					},
				},
				log: &MockLogger{},
			},
			args: args{
				mg: &v1alpha1.Role{
					Spec: v1alpha1.RoleSpec{
						ForProvider: v1alpha1.RoleParameters{
							RoleName: testRoleName,
						},
					},
				},
			},
			want: want{
				err: fmt.Errorf(errCreateRole, errBoom),
			},
		},
		"Success": {
			reason: "No error should be returned when we successfully create a role",
			fields: fields{
				client: mockClient{
					MockCreate: func(ctx context.Context, parameters *v1alpha1.RoleParameters) error {
						return nil
					},
				},
				log: &MockLogger{},
			},
			args: args{
				mg: &v1alpha1.Role{
					Spec: v1alpha1.RoleSpec{
						ForProvider: v1alpha1.RoleParameters{
							RoleName: testRoleName,
						},
					},
				},
			},
			want: want{
				err: nil,
				c:   managed.ExternalCreation{ConnectionDetails: managed.ConnectionDetails{}},
			},
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			e := external{client: tc.fields.client, log: tc.fields.log}
			got, err := e.Create(tc.args.ctx, tc.args.mg)
			if diff := cmp.Diff(tc.want.err, err, test.EquateErrors()); diff != "" {
				t.Errorf("\n%s\ne.Create(...): -want error, +got error:\n%s\n", tc.reason, diff)
			}
			if diff := cmp.Diff(tc.want.c, got); diff != "" {
				t.Errorf("\n%s\ne.Create(...): -want, +got:\n%s\n", tc.reason, diff)
			}
		})
	}
}

func TestDelete(t *testing.T) {
	errBoom := errors.New("boom")

	type fields struct {
		client role.RoleClient
		log    logging.Logger
	}

	type args struct {
		ctx context.Context
		mg  resource.Managed
	}

	type want struct {
		err error
	}

	cases := map[string]struct {
		reason string
		fields fields
		args   args
		want   want
	}{
		"ErrNotRole": {
			reason: "An error should be returned if the managed resource is not a *Role",
			args: args{
				mg: nil,
			},
			want: want{
				err: errors.New(errNotRole),
			},
		},
		"ErrDelete": {
			reason: "Any errors encountered while deleting the role should be returned",
			fields: fields{
				client: mockClient{
					MockDelete: func(ctx context.Context, parameters *v1alpha1.RoleParameters) error {
						return errBoom
					},
				},
				log: &MockLogger{},
			},
			args: args{
				mg: &v1alpha1.Role{
					Spec: v1alpha1.RoleSpec{
						ForProvider: v1alpha1.RoleParameters{
							RoleName: testRoleName,
						},
					},
				},
			},
			want: want{
				err: fmt.Errorf(errDropRole, errBoom),
			},
		},
		"Success": {
			reason: "No error should be returned when we successfully delete a role",
			fields: fields{
				client: mockClient{
					MockDelete: func(ctx context.Context, parameters *v1alpha1.RoleParameters) error {
						return nil
					},
				},
				log: &MockLogger{},
			},
			args: args{
				mg: &v1alpha1.Role{
					Spec: v1alpha1.RoleSpec{
						ForProvider: v1alpha1.RoleParameters{
							RoleName: testRoleName,
						},
					},
				},
			},
			want: want{
				err: nil,
			},
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			e := external{client: tc.fields.client, log: tc.fields.log}
			_, err := e.Delete(tc.args.ctx, tc.args.mg)
			if diff := cmp.Diff(tc.want.err, err, test.EquateErrors()); diff != "" {
				t.Errorf("\n%s\ne.Delete(...): -want error, +got error:\n%s\n", tc.reason, diff)
			}
		})
	}
}

func TestBuildDesiredParameters(t *testing.T) {
	cases := map[string]struct {
		reason string
		cr     *v1alpha1.Role
		want   *v1alpha1.RoleParameters
	}{
		"AllFields": {
			reason: "All ForProvider fields should be copied verbatim, preserving case and special characters",
			cr: &v1alpha1.Role{
				Spec: v1alpha1.RoleSpec{
					ForProvider: v1alpha1.RoleParameters{
						RoleName:         "sap.hana::MixedCase_Role",
						Schema:           "mySchema",
						Privileges:       []string{`SELECT ON SCHEMA "testSchema"`, createAnyPrivilege},
						LdapGroups:       []string{"cn=Securities_DBA,OU=Groups,dc=example,dc=com"},
						NoGrantToCreator: true,
						Rolegroup:        "MY_ROLEGROUP",
					},
				},
			},
			want: &v1alpha1.RoleParameters{
				RoleName:         "sap.hana::MixedCase_Role",
				Schema:           "mySchema",
				Privileges:       []string{`SELECT ON SCHEMA "testSchema"`, createAnyPrivilege},
				LdapGroups:       []string{"cn=Securities_DBA,OU=Groups,dc=example,dc=com"},
				NoGrantToCreator: true,
				Rolegroup:        "MY_ROLEGROUP",
			},
		},
		"RolesNormalizedToCanonicalQuotedForm": {
			// buildDesiredParameters is a verbatim copy — normalization now happens
			// in Observe/Update (mirroring the user controller), so this asserts the
			// factory copies roles unchanged. The quoted-vs-unquoted comparison is
			// locked by TestObserve's UpToDate case below.
			reason: "buildDesiredParameters copies all fields verbatim, including roles",
			cr: &v1alpha1.Role{
				Spec: v1alpha1.RoleSpec{
					ForProvider: v1alpha1.RoleParameters{
						RoleName:   testRoleName,
						Privileges: []string{createAnyPrivilege},
						Roles: []string{
							"MY_ROLE",
							`"CONTAINER"."ns::reader" WITH ADMIN OPTION`,
						},
					},
				},
			},
			want: &v1alpha1.RoleParameters{
				RoleName:   testRoleName,
				Privileges: []string{createAnyPrivilege},
				Roles: []string{
					"MY_ROLE",
					`"CONTAINER"."ns::reader" WITH ADMIN OPTION`,
				},
			},
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			got := buildDesiredParameters(tc.cr)
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("\n%s\nbuildDesiredParameters(...): -want, +got:\n%s\n", tc.reason, diff)
			}
		})
	}
}

// TestUpdate verifies that Update computes its grant/revoke diffs from the
// observed state stored in cr.Status.AtProvider (which Observe populates from
// the DB) versus the desired spec, and that Update does NOT overwrite
// status.atProvider from spec. This pins the fix for the status-pollution bug:
// previously Create/Update stamped spec values into atProvider, which made the
// Update diff compare spec-against-spec and hid real drift.
func TestUpdate(t *testing.T) {
	sortStrings := cmpopts.SortSlices(func(a, b string) bool { return a < b })

	// A role whose observed state (from the DB, via Observe) differs from the
	// desired spec: observed has role "OLD_ROLE" and privilege "OLD_PRIV"; the
	// spec wants role "NEW_ROLE" and privilege "NEW_PRIV". Update must therefore
	// grant the NEW_* entries and revoke the OLD_* entries.
	observed := v1alpha1.RoleObservation{
		RoleName:   testRoleName,
		Privileges: []string{"OLD_PRIV"},
		Roles:      []string{`"OLD_ROLE"`},
	}
	cr := &v1alpha1.Role{
		Spec: v1alpha1.RoleSpec{
			ForProvider: v1alpha1.RoleParameters{
				RoleName:   testRoleName,
				Privileges: []string{"NEW_PRIV"},
				Roles:      []string{`"NEW_ROLE"`},
			},
		},
	}
	cr.Status.AtProvider = observed

	var gotPrivGrant, gotPrivRevoke, gotRoleGrant, gotRoleRevoke []string
	mc := mockClient{
		MockUpdatePrivileges: func(ctx context.Context, parameters *v1alpha1.RoleParameters, grant, revoke []string) error {
			gotPrivGrant, gotPrivRevoke = grant, revoke
			return nil
		},
		MockUpdateRoles: func(ctx context.Context, parameters *v1alpha1.RoleParameters, grant, revoke []string) error {
			gotRoleGrant, gotRoleRevoke = grant, revoke
			return nil
		},
	}

	e := external{client: mc, log: &MockLogger{}, kube: &test.MockClient{MockStatusUpdate: test.NewMockSubResourceUpdateFn(nil)}}
	if _, err := e.Update(context.Background(), cr); err != nil {
		t.Fatalf("Update(...) unexpected error: %v", err)
	}

	if diff := cmp.Diff([]string{"NEW_PRIV"}, gotPrivGrant, sortStrings); diff != "" {
		t.Errorf("privileges to grant: -want, +got:\n%s", diff)
	}
	if diff := cmp.Diff([]string{"OLD_PRIV"}, gotPrivRevoke, sortStrings); diff != "" {
		t.Errorf("privileges to revoke: -want, +got:\n%s", diff)
	}
	if diff := cmp.Diff([]string{`"NEW_ROLE"`}, gotRoleGrant, sortStrings); diff != "" {
		t.Errorf("roles to grant: -want, +got:\n%s", diff)
	}
	if diff := cmp.Diff([]string{`"OLD_ROLE"`}, gotRoleRevoke, sortStrings); diff != "" {
		t.Errorf("roles to revoke: -want, +got:\n%s", diff)
	}

	// Update must NOT overwrite status.atProvider from spec — it stays as the
	// observed state until the next Observe re-reads the DB.
	if diff := cmp.Diff(observed, cr.Status.AtProvider); diff != "" {
		t.Errorf("Update(...) must not mutate status.atProvider from spec: -want, +got:\n%s", diff)
	}
}

// TestObservePrivilegePolicySwitch verifies status and ownership across policy changes.
func TestObservePrivilegePolicySwitch(t *testing.T) {
	database := []string{createAnyPrivilege, sparqlUpdatePrivilege}
	cr := &v1alpha1.Role{Spec: v1alpha1.RoleSpec{ForProvider: v1alpha1.RoleParameters{
		RoleName: testRoleName, Privileges: []string{createAnyPrivilege},
	}}}
	e := external{log: &MockLogger{}, client: mockClient{
		MockRead: func(context.Context, *v1alpha1.RoleParameters) (*v1alpha1.RoleObservation, error) {
			return &v1alpha1.RoleObservation{RoleName: testRoleName, Privileges: database}, nil
		},
	}}
	for _, policy := range []string{"", "strict", laxPolicy, "strict"} {
		cr = cr.DeepCopy()
		cr.Spec.ForProvider.PrivilegeManagementPolicy = policy
		obs, err := e.Observe(context.Background(), cr)
		if err != nil {
			t.Fatal(err)
		}
		want := database
		if policy == laxPolicy {
			want = []string{createAnyPrivilege}
		}
		if diff := cmp.Diff(want, cr.Status.AtProvider.Privileges); diff != "" {
			t.Fatalf("policy %q status (-want +got): %s", policy, diff)
		}
		if obs.ResourceUpToDate != (policy == laxPolicy) {
			t.Fatalf("policy %q: unexpected drift result", policy)
		}
		if diff := cmp.Diff([]string{createAnyPrivilege}, cr.Status.ManagedPrivileges); diff != "" {
			t.Fatalf("policy %q ownership (-want +got): %s", policy, diff)
		}
	}
}

// TestObserveLaxPolicy verifies that external grants cause neither drift nor status growth.
func TestObserveLaxPolicy(t *testing.T) {
	database := []string{createAnyPrivilege, sparqlUpdatePrivilege}
	// DB has SPARQL UPDATE (external) + CREATE ANY (in spec).
	// Under lax, SPARQL UPDATE is filtered → observed == spec → upToDate.
	cr := &v1alpha1.Role{
		Spec: v1alpha1.RoleSpec{
			ForProvider: v1alpha1.RoleParameters{
				RoleName:                  testRoleName,
				Privileges:                []string{createAnyPrivilege},
				PrivilegeManagementPolicy: laxPolicy,
			},
		},
	}

	mc := mockClient{
		MockRead: func(_ context.Context, _ *v1alpha1.RoleParameters) (*v1alpha1.RoleObservation, error) {
			return &v1alpha1.RoleObservation{
				RoleName:   testRoleName,
				Privileges: database,
			}, nil
		},
	}

	e := external{client: mc, log: &MockLogger{}}
	obs, err := e.Observe(context.Background(), cr)
	if err != nil {
		t.Fatalf("Observe(...) unexpected error: %v", err)
	}
	if !obs.ResourceExists {
		t.Error("Observe(...) ResourceExists: want true, got false")
	}
	if !obs.ResourceUpToDate {
		t.Error("Observe(...) ResourceUpToDate: want true under lax policy with only external extra privileges, got false")
	}
	if diff := cmp.Diff([]string{createAnyPrivilege}, cr.Status.AtProvider.Privileges); diff != "" {
		t.Fatalf("managed observation (-want +got): %s", diff)
	}
}

// TestUpdateLaxPolicyNoRevoke verifies that Update never revokes externally-granted
// privileges (privileges in status.atProvider but not in the spec) under lax policy.
func TestUpdateLaxPolicyNoRevoke(t *testing.T) {
	// status.atProvider reflects DB state: spec privilege + external privilege.
	// Under lax policy, only the spec privilege should appear in toRevoke calc —
	// so MockUpdatePrivileges must receive an empty revoke list.
	cr := &v1alpha1.Role{
		Spec: v1alpha1.RoleSpec{
			ForProvider: v1alpha1.RoleParameters{
				RoleName:                  testRoleName,
				Privileges:                []string{createAnyPrivilege},
				PrivilegeManagementPolicy: laxPolicy,
			},
		},
	}
	cr.Status.AtProvider = v1alpha1.RoleObservation{
		RoleName:   testRoleName,
		Privileges: []string{createAnyPrivilege, sparqlUpdatePrivilege},
	}

	var gotGrant, gotRevoke []string
	mc := mockClient{
		MockUpdatePrivileges: func(_ context.Context, _ *v1alpha1.RoleParameters, grant, revoke []string) error {
			gotGrant, gotRevoke = grant, revoke
			return nil
		},
	}

	e := external{client: mc, log: &MockLogger{}}
	if _, err := e.Update(context.Background(), cr); err != nil {
		t.Fatalf("Update(...) unexpected error: %v", err)
	}

	// createAnyPrivilege is already observed → not in grant list.
	// SPARQL UPDATE is external → must not appear in revoke list.
	if len(gotGrant) != 0 {
		t.Errorf("Update(...) privileges to grant: want [], got %v", gotGrant)
	}
	if len(gotRevoke) != 0 {
		t.Errorf("Update(...) privileges to revoke: want [] (external privilege must not be revoked under lax), got %v", gotRevoke)
	}
}

// Exercise persisted ownership across reconciliations, including a failed revoke.
func TestLaxPrivilegeOwnershipLifecycle(t *testing.T) {
	cr := &v1alpha1.Role{Spec: v1alpha1.RoleSpec{ForProvider: v1alpha1.RoleParameters{
		RoleName: testRoleName, Privileges: []string{createAnyPrivilege}, PrivilegeManagementPolicy: laxPolicy,
	}}}
	database := []string{sparqlUpdatePrivilege}
	var grants, revokes []string
	failRevoke := false
	e := external{kube: &test.MockClient{MockStatusUpdate: test.NewMockSubResourceUpdateFn(nil)}, log: &MockLogger{}, client: mockClient{
		MockRead: func(context.Context, *v1alpha1.RoleParameters) (*v1alpha1.RoleObservation, error) {
			return &v1alpha1.RoleObservation{RoleName: testRoleName, Privileges: append([]string(nil), database...)}, nil
		},
		MockUpdatePrivileges: func(_ context.Context, _ *v1alpha1.RoleParameters, grant, revoke []string) error {
			grants, revokes = grant, revoke
			if failRevoke {
				return errors.New("revoke failed")
			}
			database = append(database, grant...)
			for _, p := range revoke {
				for i, observed := range database {
					if p == observed {
						database = append(database[:i], database[i+1:]...)
						break
					}
				}
			}
			return nil
		},
	}}
	observe := func(wantUpToDate bool, wantManaged []string) {
		t.Helper()
		obs, err := e.Observe(context.Background(), cr)
		if err != nil {
			t.Fatal(err)
		}
		if obs.ResourceUpToDate != wantUpToDate {
			t.Fatalf("upToDate = %v, want %v", obs.ResourceUpToDate, wantUpToDate)
		}
		if diff := cmp.Diff(wantManaged, cr.Status.ManagedPrivileges, cmpopts.EquateEmpty()); diff != "" {
			t.Fatalf("managed privileges (-want +got): %s", diff)
		}
		if diff := cmp.Diff(wantManaged, cr.Status.AtProvider.Privileges, cmpopts.EquateEmpty()); diff != "" {
			t.Fatalf("managed observation (-want +got): %s", diff)
		}
	}
	observe(false, nil)
	if _, err := e.Update(context.Background(), cr); err != nil {
		t.Fatal(err)
	}
	if diff := cmp.Diff([]string{createAnyPrivilege}, grants); diff != "" {
		t.Fatalf("grants: %s", diff)
	}
	if len(revokes) != 0 {
		t.Fatalf("external privilege revoked: %v", revokes)
	}
	if diff := cmp.Diff([]string{createAnyPrivilege}, cr.Status.ManagedPrivileges); diff != "" {
		t.Fatalf("grant ownership before Observe (-want +got): %s", diff)
	}
	// Ownership must survive a status deepcopy, as it does across API round trips.
	cr = cr.DeepCopy()
	cr.Spec.ForProvider.Privileges = nil
	observe(false, []string{createAnyPrivilege})
	failRevoke = true
	if _, err := e.Update(context.Background(), cr); err == nil {
		t.Fatal("expected revoke failure")
	}
	observe(false, []string{createAnyPrivilege})
	failRevoke = false
	if _, err := e.Update(context.Background(), cr); err != nil {
		t.Fatal(err)
	}
	if len(grants) != 0 {
		t.Fatalf("unexpected grants: %v", grants)
	}
	if diff := cmp.Diff([]string{createAnyPrivilege}, revokes); diff != "" {
		t.Fatalf("revokes: %s", diff)
	}
	observe(true, nil)
	if diff := cmp.Diff([]string{sparqlUpdatePrivilege}, database); diff != "" {
		t.Fatalf("external privilege was not preserved: %s", diff)
	}
}
