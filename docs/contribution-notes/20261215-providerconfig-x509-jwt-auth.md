# X.509 and JWT Authentication for the ProviderConfig

- Status: proposed
- Date: 2026-12-15
- Tags: ProviderConfig, X.509, JWT, OIDC, Gardener, bootstrap

Technical Story:
As a platform operator running the HANA provider on managed Gardener clusters, I want the provider to connect to HANA with a client certificate or a Kubernetes-issued JWT instead of a stored `DBADMIN` password, and I want a documented way to get from a fresh instance (only `DBADMIN` + password) to that setup.

## Context and Problem Statement

The provider can already manage the HANA side of certificate and JWT authentication (`Certificate`, `X509Provider`, `JWTProvider`, `PublicKey`, `PersonalSecurityEnvironment`, and `User` identities). It cannot *use* them for its own connection:

- `ProviderConfig` only references one Secret with `endpoint`, `port`, `username` and `password`.
- `internal/clients/hana/hana.go` builds a password DSN from that Secret.
- Every reconciler repeats the same "get ProviderConfig, get Secret, `db.Connect(secret.Data)`" block, and reads `username` from the Secret to use as the grantor (`GRANT ... TO ...`).

Consequences: the provider can only authenticate with a password that is stored in a Secret on the control plane. It has no way to deactivate a user, and the provider docs have no guidance on creating a user with the right permissions. The quick start therefore uses the `DBADMIN` password for day-to-day reconciliation.

## Goals

- `ProviderConfig` can authenticate with an X.509 client certificate or a JWT.
- Password authentication keeps working unchanged and remains the default.
- On-premise HANA with a private CA can be verified (custom trust anchor).
- A documented, declarative path from `DBADMIN` + password to a least-privilege operator user, ending with `DBADMIN` out of the day-to-day path.

## Non-goals

- A new `Bootstrap` CRD or a `bootstrap` credential mode on the ProviderConfig. The bootstrap is an example bundle of existing CRDs plus documentation (see [DBADMIN deactivation](#dbadmin-deactivation) for why).
- Orchestration of the whole setup. Sequencing and gating is the job of the orchestrator (for example kro), not the provider.
- TokenRequest (minted ServiceAccount tokens) in the first iteration. The API leaves room for it.

## Decision Drivers

- Match the conventions other Crossplane providers use, so users and policy tooling recognise the shape. The upjet AWS provider uses one `credentials.source` discriminator, and a nested `tokenConfig.source` of `Secret`, `Filesystem` or `ServiceAccount`.
- Avoid a `Connector` signature change that would conflict with the connection-pool work in [#185](https://github.com/SAP/crossplane-provider-hana/pull/185), which already rewrites all reconcilers' `Connect`/`Disconnect`.
- Smallest viable change: no new credential file formats, no temp files for key material.

## Decision Outcome

### API

```yaml
apiVersion: hana.sap.crossplane.io/v1alpha1
kind: ProviderConfig
spec:
  credentials:
    source: Secret | X509 | JWT          # Secret (password) remains the default behaviour
    connectionSecretRef:                 # endpoint, port; username + password for Secret
      name: hana-conn
      namespace: crossplane-system
    x509:                                # only when source == X509
      clientCertSecretRef:               # kubernetes.io/tls Secret: tls.crt, tls.key
        name: hana-operator-cert
        namespace: crossplane-system
    jwt:                                 # only when source == JWT
      tokenConfig:
        source: Filesystem               # ServiceAccount (TokenRequest) can be added later
        fs:
          path: /var/run/secrets/hana/token
```

- `source` is extended with `X509` and `JWT`. CEL rules enforce that `x509` / `jwt` are set if and only if the matching source is selected (same pattern as the AWS provider).
- The connection Secret may contain an optional `ca.crt` key. When present, it is the trust anchor used to verify the HANA server certificate (custom CA for on-premise instances). HANA Cloud uses publicly trusted CAs and needs nothing. No new API field is required.
- `tokenConfig.source: ServiceAccount` is intentionally not part of the first iteration (it becomes necessary where the provider pod cannot get a token volume, see [Security considerations](#security-considerations)); it would mint tokens through the TokenRequest API and needs `create` on `serviceaccounts/token` for the provider. See [Security considerations](#security-considerations).

### Choosing between JWT and X.509

Both are first-class and both are verified end to end, including expiry and refresh. Where an issuer is available, prefer JWT: tokens are short-lived and renewed by the kubelet, there is no private key in a Secret, and the `Filesystem` source needs no Kubernetes API access or RBAC in the provider. Use X.509 where JWT does not fit: HANA cannot reach the cluster issuer and you do not want to rotate a static `PublicKey` by hand, the cluster has no usable issuer, or the provider pod cannot get a token volume and the `ServiceAccount` source is not available. JWT is built first because it carries the shared plumbing; X.509 follows as a small increment.

### Connection handling

- `xsql.Connector.Connect(ctx, map[string][]byte)` keeps its signature. Auth material travels in the same map under well-known keys: `tls.crt` / `tls.key` (X509), a token descriptor (JWT), `ca.crt` (custom CA).
- A single shared helper replaces the repeated block in the reconcilers: it resolves the ProviderConfig, reads the referenced Secrets, builds the map, and returns the DB lease plus the connecting username. This lands **after** #185 to avoid conflicts.
- For X509 and JWT the Secret has no `username`, so the helper resolves it with `SELECT CURRENT_USER FROM DUMMY` after connecting. The username is used as the grantor for privilege and role grants.
- The `hana` package opens X509/JWT/custom-CA connections through go-hdb's `ConnectorConfig` (`driver.NewConfigConnector` + `sql.OpenDB`) instead of a DSN string. The trust anchor is built from the PEM bytes in memory (`x509.CertPool`), never written to disk.
- **Pool keys.** #185 fingerprints the credentials with an HMAC. For X509 the fingerprint covers endpoint, port, certificate and key, so a rotated certificate opens a new pool and #185's idle eviction closes the old one. For JWT the fingerprint covers the token *source* (file path), not the token. go-hdb takes an initial `Token` plus an optional `RefreshToken` callback, and calls the callback only after an authentication failure on connect, then retries with the new token (see [Resolved items](#resolved-items)). The pool is therefore opened with the token read from the file and the callback re-reads the file, so the first new physical connection after the token expires costs one failed attempt. Keying by token would instead open a new pool at every rotation. This follows the AWS provider, which keys its credential cache by ServiceAccount identity rather than by token.
- Existing sessions survive token and certificate expiry. Revoking access therefore means disabling or removing the HANA user or identity, not only rotating the credential.

### Bootstrap

A fresh HANA Cloud instance has `DBADMIN` and its password. The bundle in `examples/bootstrap/` moves from there to a least-privilege operator user using only existing CRDs and two ProviderConfigs:

1. `bootstrap` ProviderConfig: the existing `DBADMIN` password Secret.
2. Trust objects through `bootstrap`:
   - X509: `Certificate` (the CA) → `X509Provider` → `PersonalSecurityEnvironment`.
   - JWT: `PublicKey` → `JWTProvider` → `PersonalSecurityEnvironment` (purpose `JWT`).
3. A dedicated `Usergroup` (`CROSSPLANE`), a `Role` holding the operator privileges, and a `User` that is not restricted (password disabled, `enableClientConnect: true`; a restricted user has no `PUBLIC` role and cannot read the catalog views the provider needs) with the x509 or JWT identity. Users the control plane manages must set `usergroup: CROSSPLANE` (the CRD default is `DEFAULT`); see [Resolved items](#resolved-items) for why.
4. `operator` ProviderConfig: `source: X509` or `JWT`. All workload resources reference this one.
5. Retire `DBADMIN`: deactivate it (SAP recommends this in production; it cannot be deleted), either with a `User` that sets `deactivated: true` (see [DBADMIN deactivation](#dbadmin-deactivation)) or manually with `ALTER USER DBADMIN DEACTIVATE USER NOW;`. The bundle also creates an `AuditPolicy` on `ALTER USER`, because anyone with `OPERATOR` on the `DEFAULT` user group can reactivate `DBADMIN` (`ALTER USER DBADMIN ACTIVATE USER NOW`). The `DBADMIN` password stays sealed for break-glass use and must be changed after any reactivation. Source: SAP HANA Cloud Database Administration Guide, "Deactivate the DBADMIN User".

The operator can only re-grant privileges it holds `WITH ADMIN OPTION`, which bounds what the control plane can delegate.

Resources created through `bootstrap` can no longer reconcile once `DBADMIN` is deactivated (Connect fails and they report `Synced=False`; `Ready` is not reset). Create them with `deletionPolicy: Orphan`: a deleted managed resource with that policy skips Connect and Observe, so it cannot get stuck. Once they are removed, the `bootstrap` ProviderConfig can be deleted too (a ProviderConfig is blocked from deletion while any resource still uses it). The HANA objects remain, and you declare the same resources again with `providerConfigRef: operator`; the operator holds the privileges listed in [Resolved items](#resolved-items). Adoption by external name has to be confirmed for each resource kind (see [Live verification](#live-verification)).

### DBADMIN deactivation

The goal is a database set up end to end with `DBADMIN` deactivated, orchestrated by kro. kro orders and gates Kubernetes resources, but it cannot run SQL (CEL has no side effects), so the SQL has to come from the provider. Options considered:

| Option | Verdict |
|---|---|
| kro `Job` running `hdbsql` | Rejected: needs an image (`hdbsql` is not freely redistributable), mounts the `DBADMIN` secret into a pod, adds a second credential path and has no status model. |
| `bootstrap` credential mode on the ProviderConfig | Rejected: `source` describes where credentials come from, not an action; a ProviderConfig is passive in Crossplane and this would make it run privileged SQL invisibly; a one-shot action cannot self-heal inside a reconciled object; it duplicates the existing CRDs and hard-codes the privilege set. |
| Dedicated one-shot managed resource with a `verifiedBy` ProviderConfig guard | Viable and isolated, with the strongest lockout protection, but adds a new kind to maintain. Kept as the fallback. |
| `User` for `DBADMIN` with `privilegeManagementPolicy: lax` | Rejected as is: `lax` covers privileges only. The controller would revoke roles `DBADMIN` holds but the spec does not list, force password lifetime check, client connect, user group, parameters and identities to the CRD defaults, and run `DROP USER DBADMIN` on delete. |
| **`User.spec.forProvider.deactivated` with an early return (chosen)** | Smallest change, no new CRD, and the field is useful for any user. |

**Decision.** Add `deactivated` (HANA's term is "deactivate"; `disabled` would be confused with `isPasswordEnabled`, `isJWTEnabled` and `isX509Enabled`) to the `User` resource. When it is true the controller does nothing else:

- **Observe:** before resolving provider references or reading the password Secret, read `USER_DEACTIVATED` from `USERS`. Report the user as existing, and up to date only if it is deactivated. No diff of roles, privileges, parameters or identities runs.
- **Update:** run `ALTER USER <name> DEACTIVATE USER NOW` and return.
- **Create:** if the user does not exist, create it normally, then deactivate it.
- **Re-activation (`true` → `false`):** run the full diff first and `ACTIVATE USER NOW` last, so the user never becomes active with stale grants. While a user is deactivated its spec is not enforced; this is part of the field's documentation.

**Who runs the deactivation (verified on a live instance).** `DBADMIN` cannot deactivate itself: `ALTER USER DBADMIN DEACTIVATE USER NOW` on a `DBADMIN` session fails with `User is not allowed to alter this for himself`. Another user holding `OPERATOR` on `DEFAULT` can deactivate and reactivate `DBADMIN`, and after deactivation `DBADMIN`'s already open sessions keep answering while new connections fail with `authentication failed`. So the `DBADMIN` `User` is reconciled through the `operator` ProviderConfig, not through `bootstrap`. The operator does not hold `OPERATOR` on `DEFAULT` permanently, because that would also let a compromised control plane reactivate `DBADMIN` and reset its password. Instead:

- `bootstrap` (`DBADMIN`) creates a role `DEFAULT_OPERATOR_TEMP` holding `USERGROUP OPERATOR ON USERGROUP DEFAULT` and grants it to the operator.
- The operator deactivates `DBADMIN`, then drops the role. The operator holds `ROLE ADMIN`, so it can drop it, and afterwards it can neither reactivate `DBADMIN` nor reset its password, nor put the privilege into a new role (it does not hold it WITH GRANT OPTION). Verified: after the drop, `ALTER USER ... ACTIVATE USER NOW` and `ALTER USER ... PASSWORD` are rejected with `insufficient privilege`.
- The role must be dropped, not only revoked from the operator: `ROLE ADMIN` lets the operator re-grant any existing role.

Two CEL rules guard `DBADMIN` (matched case-insensitively): it may only be declared with `deactivated: true`, so the full diff can never run on it, and it requires `deletionPolicy: Orphan`, so a delete never issues `DROP USER DBADMIN`. This also keeps reactivation of `DBADMIN` a human break-glass action rather than something the provider can do.

**Orchestration (kro, outside the provider).**

1. `bootstrap` creates the operator identity and the temporary role `DEFAULT_OPERATOR_TEMP` (granted to the operator), all with `deletionPolicy: Orphan`.
2. The `DBADMIN` `User` (`deactivated: true`, `deletionPolicy: Orphan`) is declared against the `operator` ProviderConfig. kro creates it only after an operator-ProviderConfig resource (for example the `Usergroup`) is Ready, which proves the operator can connect and hold privileges, and after the temporary role is granted. This gate is the only lockout protection; the provider does not verify the operator itself.
3. When the `DBADMIN` `User` is Ready, kro switches the temporary `Role` to the `operator` ProviderConfig (`providerConfigRef` is mutable; in the RGD it is a conditional on the readiness of the `DBADMIN` user) and then prunes it with `deletionPolicy: Delete`, which runs `DROP ROLE` through the operator. Its spec keeps the privilege, so the observed state matches and no revoke is attempted: `Role` has no `privilegeManagementPolicy` (only `User` does), and a revoke would have to come from the grantor, `DBADMIN`. The operator's own `User` is re-declared against `operator` with its `roles` list matching reality (without the temporary role), so the controller does not try to alter the operator itself, which HANA forbids. Both the ProviderConfig switch and the self-alter point are untested in a cluster; the SQL (`DROP ROLE` by the operator removes the privilege) is verified.
4. A schema flag (for example `bootstrapDone`) prunes the remaining `bootstrap` resources, and the `bootstrap` ProviderConfig is deleted. Do not combine this with kro's own `kro.run/deletion-policy: Orphaned` on the `DBADMIN` user.

The kro RGD that composes this belongs with the landscape that uses it, not in this repository. For an adopted instance (no generated password) the RGD needs an explicit `DBADMIN` secret input. The sealed `DBADMIN` password Secret remains the break-glass credential.

**Optional, independent.** A `Connected` condition on the ProviderConfig would let kro gate on the operator ProviderConfig directly instead of a probe resource.

### Security considerations

- **Admission policy.** The ProviderConfig is cluster-scoped, so whoever can create one chooses the identity. `examples/admission-policy/` contains an optional `ValidatingAdmissionPolicy` that rejects password-based ProviderConfigs, modelled on the AWS provider's `enforce-serviceaccount-only` example. It restricts the *method*, not the ServiceAccount.
- **TokenRequest (later).** `create` on `serviceaccounts/token` lets the provider mint tokens for every ServiceAccount the rule covers. If added, scope it with `resourceNames` to a dedicated ServiceAccount with no Kubernetes permissions, and pin the provider's own ServiceAccount name through the `DeploymentRuntimeConfig` `serviceAccountTemplate`, since the token `sub` embeds that name.
- **Token file.** Mount a projected `serviceAccountToken` volume with a dedicated audience through a `DeploymentRuntimeConfig`. The provider's ServiceAccount name must be pinned for the same reason. Mounting needs a way to change the provider Deployment. A platform that installs the provider for you and owns its `DeploymentRuntimeConfig` may revert your change (observed: a projected volume added to such a config was removed within about a minute). Then install the provider package yourself with your own `DeploymentRuntimeConfig` referenced through `Provider.spec.runtimeConfigRef` (verified, see [Live verification](#live-verification)), or use the `ServiceAccount` token source, which needs no pod change. The HANA JWT provider maps `sub` (for example `system:serviceaccount:crossplane-system:provider-hana`) to the operator user.
- **Key rotation.** A `PublicKey` is a static, immutable import, but a PSE (HANA certificate collection with purpose JWT) can hold several keys. HANA selects the key by the token's `kid` and falls back to the other keys in the collection. Rotate by importing the new key and adding it to `publicKeyRefs` before the cluster signs with it, then remove the old key. This depends on the platform publishing the new key before it starts signing; check the rotation procedure of your cluster. JWKS-based synchronisation through a managed PSE is a follow-up, see [Resolved items](#resolved-items).
- **Audience and algorithms.** HANA validates `iss` and `sub` (mandatory), optionally `aud`, and `exp`/`nbf` when present, at logon. The bundle adds a claim filter `aud HAS MEMBER hana`, matching the projected token's audience. Supported signature algorithms are RS256/384/512 and ES256/384/512.
- **Other issuers.** The token file is issuer-agnostic. A token from SAP Cloud Identity Services (IAS), which SAP recommends for new JWT scenarios, works the same way if an agent writes it to the file; only the `JWTProvider` issuer and the identity claim change.
- **Shared issuers.** When several JWT providers use the same issuer, HANA checks them by priority; set `priority` deliberately.
- Private keys and tokens stay in Secrets or projected files and are never logged.

## Resolved items

**1. Operator privileges.** Taken from the "Permissions" section of each statement in the SAP HANA Cloud SQL Reference (not from the provider's own SQL):

| Statement | Requires |
|---|---|
| `CREATE USER`, `ALTER USER` | `OPERATOR` object privilege on the user group the user is in; for X.509/JWT identities also `REFERENCES` on the provider |
| `CREATE X509 PROVIDER` / `CREATE JWT PROVIDER` | system privilege of the same name |
| `CREATE PSE` | `TRUST ADMIN`; a managed PSE also needs `CERTIFICATE ADMIN` |
| `ALTER PSE` (PSE with a purpose), `SET PSE ... PURPOSE` | `REFERENCES` on the PSE, plus `ALTER` on the SAML/JWT/X509 provider (or on a managed PSE). **Adding or dropping a public key also needs `ALTER` on the PSE** (verified; not stated for this case in the reference) |
| `CREATE CERTIFICATE`, `CREATE PUBLIC KEY` | `CERTIFICATE ADMIN` |
| `CREATE AUDIT POLICY` | `AUDIT ADMIN` |
| Observe objects that `DBADMIN` created (adoption) | `CATALOG READ`: without it the operator sees only privileges it holds and schemas it owns |
| `CREATE ROLE` | `ROLE ADMIN`, or `OPERATOR` on the role group |
| `CREATE ROLEGROUP` / `CREATE USERGROUP` | the system privilege of the same name |
| `CREATE SCHEMA` | `CREATE SCHEMA` |

This corrects the first draft of the bundle, which listed `USER ADMIN` and `USERGROUP OPERATOR` as system privileges. In HANA Cloud, user management is governed by `OPERATOR` on user groups. `USER ADMIN` exists in `SYS.PRIVILEGES`, but `DBADMIN` does not hold it, so `GRANT USER ADMIN` fails with `insufficient privilege`; on the tested instance only `SYSTEM` and SAP-owned technical users hold it.

Consequence for `DBADMIN`: `DBADMIN` is in the `DEFAULT` user group, and `OPERATOR` on `DEFAULT` is exactly what allows reactivating it. The CRD default for `User.usergroup` is `DEFAULT`, so granting the operator `OPERATOR` on `DEFAULT` would let the control plane manage every default-group user and reactivate `DBADMIN`. The bundles instead create a dedicated `CROSSPLANE` user group and grant `USERGROUP OPERATOR ON USERGROUP CROSSPLANE`; workload users set `usergroup: CROSSPLANE`. A user that forgets it fails with a permission error instead of silently landing in `DEFAULT`. `User` resources that already exist in `DEFAULT` have to be moved to `CROSSPLANE` (set `usergroup`) while the temporary `OPERATOR` on `DEFAULT` is still held, because a move needs `OPERATOR` on both groups; the move works through the provider (see the live verification). At the SQL level, moving any user into a group forces a password change at the next login (the target group has `force_first_password_change = TRUE`); users with a password are locked out until it is reset. The `Usergroup` resource can switch the setting off on the target group through `parameters` (lower-case `force_first_password_change`) before the move; the bundles set it on the `CROSSPLANE` group by default, so password users that Crossplane manages from Secrets are not locked out. The optional `examples/admission-policy/require-user-group.yaml` rejects `User` resources in `DEFAULT` (except `CROSSPLANE_OPERATOR` and `DBADMIN`); its CEL expressions were checked with server-side dry runs on a cluster. Users in `DEFAULT` that Crossplane does not manage cannot be managed by anyone once `DBADMIN` is deactivated. The operator user itself stays in `DEFAULT`, so the control plane cannot alter its own identity. The operator can only re-grant privileges it holds with `WITH ADMIN OPTION` or `WITH GRANT OPTION`.

**2. `DBADMIN` deactivation.** The SQL is `ALTER USER DBADMIN DEACTIVATE USER NOW` and needs `OPERATOR` on the `DEFAULT` user group (SAP HANA Cloud Administration Guide, "Deactivate the DBADMIN User"). It is implemented as `User.deactivated`; see [DBADMIN deactivation](#dbadmin-deactivation).

**3. go-hdb token refresh.** Read from the driver source (v1.19.2, `Connector.connect` and `refresh`): `RefreshToken` is **not** called for every new physical connection. The connector authenticates with its current token; only when that fails with an authentication error does it call `RefreshToken` (and `RefreshClientCert`, or re-read `ClientCertFile`/`ClientKeyFile`) and retry if the credential changed. After a successful JWT logon it keeps a session cookie and falls back to the token only when the cookie fails. The first draft of this note assumed a refresh per connection; the pool-key rule above reflects the actual behaviour. The client key for `ClientCert`/`ClientKey` must be PEM and not password-encrypted.

**4. JWKS.** Confirmed in the SQL Reference: `CREATE PSE <name> MANAGED BY JWKS URL '<url>'` creates a managed PSE that HANA refreshes every 24 hours and on restart (`REFRESH PSE` forces it). It needs `CERTIFICATE ADMIN`, and the connection to the URL must be trusted through a PSE with purpose `HTTPS`. Consequences: the JWKS URL must be reachable over HTTPS from HANA Cloud, so a private cluster issuer will not work (the Kubernetes default issuer is the API server itself, usually with a private CA and no anonymous discovery; Gardener's managed issuer publishes the discovery document and JWKS on a public host); and a new signing key must be published at least 24 hours before it is used, unless someone runs `REFRESH PSE`. The `PersonalSecurityEnvironment` CRD has no JWKS field, so this is a follow-up (a `managedByJWKSURL` field plus a `REFRESH PSE` step). The first iteration keeps static `PublicKey` imports.

Verified against a live instance with a Gardener-managed issuer (see [Live verification](#live-verification)): the managed PSE is **empty after creation** and logins fail until the first `REFRESH PSE`; after it, `M_MANAGED_PSES` shows `LAST_CHECK_STATUS=OK` and HANA creates a system-managed public key whose key id hint is the token's `kid`. On the tested instance no extra `HTTPS` PSE was needed because the issuer's publicly trusted certificate chain was accepted by default; other instances may differ.

## Live verification

These checks were run against a live SAP HANA Cloud instance.

Already verified (SAP HANA Cloud, go-hdb v1.19.2, tokens issued by a Kubernetes cluster):

- A projected ServiceAccount token with audience `hana` logs in as the mapped user, with the JWT provider claim filter `aud HAS MEMBER 'hana'` and `sub` as external identity. Works with a static `PUBLIC KEY` in a JWT PSE and with a managed JWKS PSE.
- A token with the default audience is rejected with `authentication failed`.
- go-hdb: a rejected initial token plus a `RefreshToken` callback that returns a valid one recovers on the first retry (callback called once). A genuinely expired token behaves the same (rejected with `authentication failed`, recovered once by the callback); the test used self-signed tokens, because `kubectl create token` has a ten-minute minimum.
- SQL notes: `ALTER PSE <p> ADD PUBLIC KEY <name>` takes the key name without parentheses; `CREATE USER <u> WITH IDENTITY '<sub>' FOR JWT PROVIDER <p>` takes no password options; drop the PSE before the JWT provider it is assigned to.
- In-cluster login with a managed JWKS PSE, on a second cluster whose issuer is the Gardener Discovery Server: a pod with a projected token (audience `hana`, 600 s) logs in as the mapped user. HANA reports the cluster's egress address as the client IP. The managed PSE reaches `LAST_CHECK_STATUS=OK` after `REFRESH PSE`, again without an extra `HTTPS` PSE.
- Token rotation: after the kubelet rotated the projected token (checked 14 minutes after the pod started, past the first token's 10-minute lifetime), the mounted file held a newer token and a new login with it succeeded. The client reads the file for every new connection.
- Token file through a self-installed provider: a `Provider` with the public package, plus its own `DeploymentRuntimeConfig` (`serviceAccountTemplate` name `provider-hana`, projected token volume) referenced through `runtimeConfigRef`, installs and becomes healthy in under a minute. The pod runs as that ServiceAccount, the volume is mounted, the config is not reverted, and a token for the ServiceAccount has `sub` `system:serviceaccount:crossplane-system:provider-hana` and `aud` `hana`. Not verified: a login by the provider itself (the `JWT` source does not exist yet).
- Bootstrap bundle applied through the provider (provider `v0.5.1`, names prefixed for the test): with a `bootstrap` ProviderConfig using the `DBADMIN` Secret, `PublicKey`, `JWTProvider`, `PersonalSecurityEnvironment`, `Usergroup`, `Role`, `User` and `AuditPolicy` all became Ready. A token for the provider's ServiceAccount then logged in as the operator user and created and dropped a user in the `CROSSPLANE` group and a schema, and read `SYS.USERS`. **Finding, fixed in both bundles:** the `Role` and the `User` were both named `CROSSPLANE_OPERATOR`, and HANA does not allow a user and a role with the same name: creating the user after the role fails with `SQL Error 388 - role already exists`, and creating a role after the user fails with `SQL Error 331 - user name already exists`. On the tested instance, creating a user does not create a role (no role in `SYS.ROLES` shares a name with any of its 42 users), but it does create a schema with the user's name. The role is now `CROSSPLANE_OPERATOR_ROLE`.
- Hybrid bundle: with the PSE (`MANAGED BY JWKS URL`) and the JWT provider created by SQL, applying only `Usergroup`, `Role`, `User` (with `jwtProviders[].name` instead of `providerRef`) and `AuditPolicy` also became Ready, and the operator logged in with the same result. This is `examples/bootstrap/bootstrap-jwt-jwks.yaml`. Not verified: the X.509 bundle in a cluster (it got the same role-name fix), the `operator` ProviderConfig (needs the `JWT` source), and `DBADMIN` deactivation through the provider.

Privilege checks (SAP HANA Cloud, throwaway `XPVERIFY_` objects only; `DBADMIN` and all existing objects untouched). The operator role mirrored the bundle; the operator logged in with a password because the privilege model does not depend on the authentication method. Where a first run did not match the expectation, the finding is listed below and was fixed in the bundles or recorded.

- `DBADMIN` can grant `USERGROUP OPERATOR ON USERGROUP`, and `REFERENCES`/`ALTER` on providers and PSEs, to a role (item 1).
- With exactly the bundle's privileges the operator can: `CREATE USER ... SET USERGROUP <its group>`, `ENABLE JWT`, `ADD IDENTITY ... FOR JWT PROVIDER` (rejected for a provider it lacks `REFERENCES` on), drop an identity, alter and drop users in its group (including users `DBADMIN` created there), create and drop public keys, JWT providers, PSEs, schemas, roles, audit policies and user groups, and `SET PSE ... PURPOSE` on the bootstrap PSE (item 2).
- **Finding 1, fixed in the bundles:** `ALTER PSE <p> ADD/DROP PUBLIC KEY` was rejected with `REFERENCES` on the PSE and `ALTER` on the provider; it works once the role also holds `ALTER` on the PSE.
- **Finding 2, fixed in the bundles:** a **restricted** operator cannot read any catalog view the provider queries (`SYS.USERS`, `SYS.USERGROUPS`, `SYS.ROLES`, `SYS.JWT_PROVIDERS`, `SYS.PSES`, `SYS.PUBLIC_KEYS`, `GRANTED_PRIVILEGES`, `GRANTED_ROLES`) or even `SELECT FROM DUMMY`; `CATALOG READ` does not help. `PUBLIC` cannot be granted by anyone but HANA ("Only internal user is authorized to grant role PUBLIC"). A non-restricted operator reads all of them, including users in other groups, but it only sees privilege rows and schemas that belong to it unless it holds `CATALOG READ` (see the adoption result below). The bundles therefore use a non-restricted operator.
- Boundary (item 4, on stand-ins): without `OPERATOR` on `DEFAULT` the operator cannot create users in `DEFAULT`, nor deactivate or activate a user in `DEFAULT`. `DBADMIN` itself was not touched.
- Deactivation mechanics (item 5, on a stand-in user): when another user holding `OPERATOR` on the user group deactivates the target, the target's already open session still answers and reads `USER_DEACTIVATED = TRUE`; new connections as the target are rejected with `authentication failed`; `ALTER USER` still works on the deactivated user; and the group operator can reactivate it.
- **Finding 3, verified on `DBADMIN` itself** (with the operator's temporary grant as a safety net, and `DBADMIN` reactivated afterwards): `DBADMIN` cannot deactivate itself, the operator holding `OPERATOR` on `DEFAULT` can deactivate and reactivate it, `DBADMIN`'s open session still read `USER_DEACTIVATED = TRUE` after deactivation, new `DBADMIN` connections were rejected, and after reactivation `DBADMIN` connected again. The design in [DBADMIN deactivation](#dbadmin-deactivation) follows from this. The temporary-role removal (operator drops the role, then loses the ability to reactivate) was verified on stand-in users, not on `DBADMIN`, so the instance was never left with `DBADMIN` deactivated.

Operator authentication (throwaway `XPVERIFY_` objects, 29 of 29 checks as expected). The operator authenticated with a JWT (static key in a JWT PSE) or an X.509 client certificate (signing CA in an X509 PSE) completes the same operations as with a password: create, alter and drop users, add identities, read `SYS.USERS`, rotate public keys, create and drop schemas, and it is rejected for the `DEFAULT` group. A wrong audience is rejected. An expired JWT is rejected with `authentication failed` and recovered by the `RefreshToken` callback (one call). An expired client certificate is rejected locally by go-hdb ("not in validity period") and recovered by the `RefreshClientCert` callback (one call).

- **Adoption, verified on `DBADMIN` deactivation** (provider `v0.5.1`, password-based `operator` ProviderConfig, `XPVERIFY_` objects, `DBADMIN` reactivated afterwards by a separate backup user that held `OPERATOR` on `DEFAULT`). `bootstrap` created a `Usergroup`, `Role`, operator `User` and `DbSchema` with the `DBADMIN` Secret. After `DBADMIN` was deactivated they reported `Synced=False` (`Ready` stayed `True`) while a resource created through `operator` kept working. They were deleted with `deletionPolicy: Orphan` without hanging, the HANA objects remained, and the `bootstrap` ProviderConfig could then be deleted. Declaring the same resources against `operator`:
  - `Usergroup`: adopted at once.
  - `Role`: adopted only when the operator holds `CATALOG READ`. Without it the operator sees one of the role's five privileges, tries to grant the rest and fails with `insufficient privilege`.
  - `DbSchema` owned by `DBADMIN`: without `CATALOG READ`, `SYS.SCHEMAS` does not show it to the operator, `Observe` reports it missing and `CREATE SCHEMA` fails with `SQL Error 386 - cannot use duplicate schema name`. With `CATALOG READ` it is adopted.
  - The operator's own `User`: the default `privilegeManagementPolicy: strict` treats the implicit privileges (`CREATE ANY` on its own schema, `OPERATOR` on every user group the operator created) as drift and tries to revoke them from itself (`SQL Error 7 - grantor and grantee are identical`). With `lax` it is adopted. A `User` whose status had already recorded the privileges under `strict` kept failing after the switch, so declare it with `lax` from the start.
  - The bundles now include `CATALOG READ` and `privilegeManagementPolicy: lax`.
  - **Revoke of a privilege that `DBADMIN` granted:** verified (password operator, `DBADMIN` still active). A `Role` created by `bootstrap` with three privileges was adopted by the operator and stayed `Synced`. Removing one privilege from the spec made the operator run `REVOKE`, which failed with `update failed: cannot update role: failed to revoke privileges: SQL Error 258 - insufficient privilege`, and the privilege stayed on the role (`GRANTOR = DBADMIN`). As a control, a privilege that the operator granted itself (`TRUST ADMIN`, held `WITH ADMIN OPTION`; `GRANTOR` shows the operator) was added and removed through the spec without error. After `DBADMIN` revoked the privilege by SQL, the resource became `Synced` with the privilege removed from the spec. So privileges that `DBADMIN` granted, including those of the operator's own role, can only be changed through `DBADMIN`. Grant everything that workloads need to change later from the operator, not from `bootstrap`.
  - Not covered: JWT or X.509 as the operator's credential.
  - A user group created by the operator can only be dropped by someone holding `OPERATOR` on it. Dropping the operator first left `XPVERIFY_WORKLOAD_GROUP` behind, and neither `DBADMIN` nor a recreated user of the same name could drop it. Create groups through `bootstrap` (`DBADMIN` could drop them) and delete groups before the operator.

- **Alternative: move `DBADMIN` into its own user group** (verified on `DBADMIN` itself, then restored to `DEFAULT`). The aim is to let the operator keep `OPERATOR` on `DEFAULT` permanently, so users in `DEFAULT` (the CRD default) stay manageable, while `DBADMIN` sits in a group the operator has no privilege on.
  - A third user holding `OPERATOR` on both groups moved `DBADMIN` with `ALTER USER DBADMIN SET USERGROUP <group>`. `DBADMIN` cannot do it itself (`User is not allowed to alter this for himself`). `DBADMIN` kept logging in and kept `OPERATOR` on `DEFAULT`, so it could still create and drop users there.
  - A user with `OPERATOR` on `DEFAULT` only could manage users in `DEFAULT` but could not deactivate `DBADMIN` (`insufficient privilege`). A user with `OPERATOR` on the new group only could deactivate and reactivate `DBADMIN` (the login then fails with `authentication failed`) but could not create users in `DEFAULT`.
  - **Side effect:** moving any user into a group forces a password change at the next login (`SQL Error 414 - user is forced to change password`), because the target group has `force_first_password_change = TRUE`. For a custom group this is avoided with `ALTER USERGROUP <group> SET PARAMETER 'force_first_password_change' = 'false'` (lower-case parameter name; the upper-case name is rejected as unknown). Moving `DBADMIN` back into `DEFAULT` forces a change again, and HANA refuses to reuse the last five passwords, so the original password could only be restored by setting six other passwords first. Plan for a new `DBADMIN` password if the move cannot be avoided.
  - **SAP's `DBADMIN` reset does not work while `DBADMIN` is outside `DEFAULT`.** With `DBADMIN` in its own group, the reset was run and failed: the reset user (`_SAP_DB_ACCESS_DBADMIN_RESET_OPERATOR`) connected, but the `DBADMIN` password did not change (the error text was not captured). After `DBADMIN` was moved back into `DEFAULT` with its password restored, the same reset succeeded: `DBADMIN` showed a new `LAST_PASSWORD_CHANGE_TIME` right after the reset user's `LAST_SUCCESSFUL_CONNECT`, and the old password was rejected. Only the user group differed between the two runs. The reset user holds `OPERATOR` on `DEFAULT` and `USER ADMIN`. `IS_USER_ADMIN_ENABLED` in `SYS.USERGROUPS` is `FALSE` for `DEFAULT` and for the new group, so `USER ADMIN` does not apply to user groups there, and the reset user reaches `DBADMIN` only through `OPERATOR` on `DEFAULT`. Whether `ALTER USERGROUP … ENABLE USER ADMIN` is permitted or supported on HANA Cloud was not tried.
  - **Do not use this alternative.** It breaks the documented way to recover a lost `DBADMIN` password. The bundles keep the dedicated `CROSSPLANE` group and leave `DBADMIN` in `DEFAULT`.

- Moving `User` resources between groups through the provider (provider `v0.5.1`, password users from Secrets, `privilegeManagementPolicy: lax`, run as `DBADMIN`):
  - Setting `spec.forProvider.usergroup` on a `User` moves it (`ALTER USER … SET USERGROUP`); the resource stays `Ready` and `Synced`.
  - `Usergroup.spec.forProvider.parameters.force_first_password_change: "false"` is applied to the group (`SYS.USERGROUP_PARAMETERS` shows `FALSE`; a group without it shows `TRUE`). A user moved into that group logs in normally.
  - A user moved into a group without the parameter fails to log in with `SQL Error 414`, and the provider does not notice: the `User` stays `Synced`.
  - Replacing the password in that user's Secret clears the lockout: the provider sets the password with `NO FORCE_FIRST_PASSWORD_CHANGE`, the user logs in with the new password and the resource stays `Ready`.

Still open:

1. Adoption with the `operator` ProviderConfig using **JWT or X.509**. The adoption procedure itself is verified, with a password-based operator (see [Live verification](#live-verification)); the credential source does not change how objects are found by name.

## Implementation phases

0. Merge #185 (connection pool lifecycle).
1. Shared connect helper in the reconcilers (no behaviour change).
1b. `User.deactivated` with the two CEL rules and unit tests. Independent of the authentication work; it touches Observe, Create and Update of the `User` controller, so rebase on #185.
2. JWT source with `tokenConfig.source: Filesystem`, the open path through `ConnectorConfig` and the custom CA (`ca.crt`, valid for all sources).
3. X509 source (`x509.clientCertSecretRef`, `RefreshClientCert`). Small on top of phase 2; ships as a separate PR.
4. Bootstrap bundles verified end to end against a live instance. The JWT bundles are verified up to the `operator` ProviderConfig (see [Live verification](#live-verification)); the X.509 bundle and the `operator` ProviderConfig remain, and follow phases 2 and 3.
4b. End-to-end tests run as the operator. `test/e2e` reads its connection from the `HANA_BINDINGS` secret (`endpoint`, `port`, `username`, `password`). Point it at a user created from the bootstrap bundle (password authentication is enough until phases 2 and 3 land) so a missing privilege fails a test. Add the resources the tests do not yet cover, for example a `User` in the `CROSSPLANE` group and in `DEFAULT` (expected to fail without `OPERATOR` on `DEFAULT`), an adopted `Role` and a `DbSchema` owned by another user. Keep one run as `DBADMIN` to separate privilege problems from provider bugs.
5. Managed JWKS PSE: a `PersonalSecurityEnvironment` field plus a `REFRESH PSE` step (and an `HTTPS` PSE where the issuer's certificate is not publicly trusted). Until then the [authentication guide](/docs/crossplane-provider-hana/docs/end-user-guides/authentication) documents the SQL route.
6. `ServiceAccount` token source. Optional where the provider pod can be given a token volume; required on platforms that revert changes to the provider's `DeploymentRuntimeConfig` and where installing the provider yourself is not an option.

## References

- [Add a JWT Identity Provider - SAP HANA Cloud](https://help.sap.com/docs/hana-cloud/sap-hana-cloud-database-administration-with-sap-hana-cockpit/add-jwt-identity-provider)
- [Single Sign-On Using JSON Web Tokens - SAP HANA Cloud Security Guide](https://help.sap.com/docs/hana-cloud-database/sap-hana-cloud-sap-hana-database-security-guide/single-sign-on-using-json-web-tokens)
- [Shoot Workload Identity - Gardener](https://gardener.cloud/docs/gardener/shoot/shoot-workload-identity/)
- [upjet AWS provider authentication](https://github.com/crossplane-contrib/provider-upjet-aws/blob/main/AUTHENTICATION.md)
- [go-hdb ConnectorConfig](https://pkg.go.dev/github.com/SAP/go-hdb/driver#ConnectorConfig)
- [PR #185: close HANA connection pools and manage their lifecycle](https://github.com/SAP/crossplane-provider-hana/pull/185)
