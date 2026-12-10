# terraform-applier

Heavily adapted from
[kube-applier](https://github.com/utilitywarehouse/kube-applier),
terraform-applier enables continuous deployment of Terraform code by applying
modules from a Git repository.

## Usage

### Module CRD

Terraform-applier module's run behaviour is controlled through the Module CRD. Refer to the code
or CRD yaml definition for details, an example with the default values is shown
below:

```yaml
apiVersion: terraform-applier.uw.systems/v1beta1
kind: Module
metadata:
  name: hello
spec:
  repoURL: git@github.com:utilitywarehouse/terraform-applier.git
  repoRef: master
  path: dev/hello
  schedule: "00 */1 * * *"
  planOnly: false
  allowLockFileUpdates: false
  autoApply: false
  pollInterval: 60
  runTimeout: 900
  delegateServiceAccountSecretRef: terraform-applier-delegate-token
  rbac:
    - role: Admin
      subjects:
        - name: user@email.com
          kind: User
        - name: some_group_name
          kind: Group
  backend:
    - name: bucket
      value: dev-terraform-state
    - name: region
      value: eu-west-1
    - name: key
      valueFrom:
        configMapKeyRef:
          name: hello-module-config
          key: bucket_key
  env:
    - name: AWS_REGION
      value: eu-west-1
    - name: "AWS_SECRET_ACCESS_KEY"
      valueFrom:
        secretKeyRef:
          name: hello-module-secrets
          key: AWS_SECRET_KEY
    - name: TF_APPLIER_STRONGBOX_KEYRING
      valueFrom:
        secretKeyRef:
          name: hello-module-secrets
          key: strongbox_keyring
  var:
    - name: image_id
      value: ami-abc123
    - name: availability_zone_names
      valueFrom:
        configMapKeyRef:
          name: hello-module-config
          key: availability_zone_names
```

See the documentation on the Module CRD
[spec](api/v1beta1/module_types.go)
for more details.

### Run Policy Logic

The controller determines the execution intent based on the following priority:

**Global Lock (`planOnly`: true):** The module is strictly "Read-Only."
No applies are allowed, even if manually requested.

**Manual Intent:** If a user triggers a Forced Apply from the UI/API,
the controller will attempt an apply (provided the Global Lock is off).

**Automation Policy (autoApply):** For automated runs (Schedule/Git Polling),
the controller will only apply if `autoApply` is set to true.

| Trigger Type        | planOnly: true<br>autoApply:any | planOnly: false<br>autoApply: true | planOnly: false<br>autoApply: false |
| ------------------- | ------------------------------- | ---------------------------------- | ----------------------------------- |
| Scheduled / Polling | Plan Only                       | Apply                              | Plan Only                           |
| Forced Apply (UI)   | Plan Only (Rejected)            | Apply                              | Apply                               |
| Pull Request        | Plan Only                       | Plan Only                          | Plan Only                           |

### Delegate ServiceAccount

To minimize access required by controller on other namespaces, the concept of a
delegate ServiceAccount is introduced. When fetching secrets and configmaps for the Module, terraform-applier will use the credentials defined in the Secret referenced by
`delegateServiceAccountSecretRef`. This is a ServiceAccount in the same
namespace as the Module itself and should typically be given only `GET` access to only the secrets and configmaps referenced in module CRD.

### ENV and VAR

The `envs` referenced in module will be set before the terraform run. this should not be used for any well known Terraform environment variables that are already covered in options. [more info](https://pkg.go.dev/github.com/hashicorp/terraform-exec@v0.18.1/tfexec#Terraform)

All referenced `vars` will be json encoded as key-value pair and written to temp file `*.auto.tfvars.json` in module's root folder. Terraform will load these vars during `plan` and `apply`.

### Terraform backend configuration

use `backend` to configure backend of the module. The key/value pair referenced in the module's `backend` will be set when initialising Terraform via `-backend-config="KEY=VALUE"` flag.
Please note `backend` doesn't setup new backend it only configures existing backend, please see [Partial Configuration](https://developer.hashicorp.com/terraform/language/settings/backends/configuration#partial-configuration) for more info.

### Dependency lock file

By default, terraform-applier runs `terraform init` with `-lockfile=readonly`.
If init would need to change the provider selections in `.terraform.lock.hcl`
(for example, to add a provider or resolve a different provider version), the
run fails instead of using providers that differ from the repository. A module
that has providers but no committed lock file also fails init.

The lock file must include `linux_amd64` checksums because the applier runs on
Linux. A lock file generated on macOS may only contain `darwin_amd64` `h1:`
hashes. Such a lock file fails `init -lockfile=readonly` in the runner with a
checksum verification error. Regenerate it with:

```shell
terraform providers lock -platform=linux_amd64
```

Set `allowLockFileUpdates: true` on a Module to opt out. Init can then add
providers or change versions in the temporary checkout; those changes are not
committed. Opted-out modules may download providers more often because the
plugin cache is not used to bypass checksum verification.

### Private Module Source

Terraform installs modules from Git repositories by running `git clone`, and so it will respect any local Git configuration set on your system, including credentials.
Terraform applier supports SSH credentials to fetch modules from private repository. Admin can enable this by setting `--set-git-ssh-command` flag and mounting SSH key on controller (please see `Controller config`).
once this flag is enabled controller configures `GIT_SSH_COMMAND` env with correct private key and known-hosts file path. this env will be used by `git` to fetch private repo using SSH.
Since only SSH auth method is supported module source URL should indicate SSH protocol as shown...

```
module "consul" {
  source = "git@github.com:hashicorp/example.git"
}
module "storage" {
  source = "git::ssh://username@example.com/storage.git"
}
```

Since key is set on controller it can be used by ALL modules managed by the controller. Terraform applier doesn't support private key per module yet.

### Strongbox decryption

Terraform applier supports strongbox decryption, its triggered if
`TF_APPLIER_STRONGBOX_KEYRING` or `TF_APPLIER_STRONGBOX_IDENTITY` EVN is set on module.
content of this ENV should be valid strongbox keyring file data which should include strongbox key used to encrypt secrets in the module.
TF Applier will also configure Git and Strongbox Home before running `init` to decrypt any encrypted file from remote terraform module as well.

### RBAC

Terraform applier does user authentication using OIDC flow (see Controller config).
during oidc flow it requests `openid, email, groups` scopes to get user's email and groups info as part of `id_token`.
`rbac` section of module crd can be use to set list of Admins who's allowed to do `force run`.

```
rbac:
- role: Admin
  subjects:
  - name: user@email.com
    kind: User
  - name: some_group_name
    kind: Group
```

At the moment only "Admin" role is supported, value of subjects can be either `email address` of users as kind `User` or the group name as kind `Group`.

**If `OIDC Issuer` is not set then web server will skip authentication and all `force run` requests will be allowed.**

### Graceful shutdown

To make sure all terraform module run does complete in finite time `runTimeout` is added to the module spec.
default value is `900s` and MAX value is `1800s`. Terraform run `(init,plan and apply if required)` should finish in this time otherwise it will be forced shutdown.

If controller received TERM signal during a module run, then it will try and finish current stage of the run (either `init`, `plan` or `apply`) without the force shutdown. during this case it will not process next stage. eg. if TERM signal received during `plan` stage then
it will not do `apply` even if drift is detected.

Controller will force shutdown on current stage run if it takes more time then `TERMINATION_GRACE_PERIOD` set on controller.

### Git Sync

Terraform-applier uses [git-mirror](https://github.com/utilitywarehouse/git-mirror) package to sync git repositories.
This package supports mirroring multiple repositories and all available references.
Because of this terraform-applier can also support different revisions on same repo. it can be set in module CRD by `repoRef` field.
Use following config to add repositories. supported urls formats are
'git@host.xz:org/repo.git','ssh://git@host.xz/org/repo.git' or 'https://host.xz/org/repo.git'

```yaml
git_mirror:
  defaults:
    interval: 1m # defaults to 30s
    git_gc: always # defaults to always
    auth:
      ssh_key_path: /etc/git-secret/ssh # defaults to --git-ssh-key-file flag
      ssh_known_hosts_path: /etc/git-secret/known_hosts # defaults to --git-ssh-known-hosts
  repositories:
    - remote: git@github.com:utilitywarehouse/terraform-applier.git
    - remote: git@github.com:utilitywarehouse/other-repo.git
```

### Git PR Planner

Terraform-applier can run terraform plan for open Pull Requests and post plan run outputs as PR comments.
To enable that, terraform-applier does the following:

1. Receives a webhook from Github notifying about a change in open Pull Requests e.g. new PR created, new commit pushed, new comment posted, etc.
2. Requests more information from Github about the PR: list of commits, comments, files updated, etc.
3. If plan run needs to be executed due to new commit or user request via comments e.g. `@terraform-applier plan <module name>`, the request gets verified and forwarded to the Terraform Runner
4. The run output gets posted to the PR comments as soon as run is finished and stored in Redis

Apart from listening to webhooks terraform-applier also runs polling jobs at a set interval (every 10 minutes by default). These jobs help making sure no webhooks were missed and there are no outstanding requests.

PR Planner feature is enabled by default, but can be disabled either for a specific module by setting `planOnPR` to `false` in the module spec, or by setting `DISABLE_PR_PLANNER` env var to `false` to be disabled entirely across all modules.

### Controller config

- `--repos-root-path (REPOS_ROOT_PATH)` - (default: `/src`) Absolute path to the directory containing all repositories of the modules.
  This dir will be cleared on start.
- `--config (TF_APPLIER_CONFIG)` - (default: `/config/config.yaml`) Path to the tf applier config file containing repository config. The `policies` key in this file enables OPA policy enforcement (see [Policy enforcement](#policy-enforcement)).
- `--min-interval-between-runs (MIN_INTERVAL_BETWEEN_RUNS)` - (default: `60`) The minimum interval in seconds, user can set between 2 consecutive runs. This value defines the frequency of runs.
- `--termination-grace-period (TERMINATION_GRACE_PERIOD)` - (default: `60`) Termination grace period is the ime given to
  the running job to finish current run after 1st TERM signal is received. After this timeout runner will be forced to shutdown.
  Ideally this timeout should be just below the `terminationGracePeriodSeconds` set on controller pod.
- `--terraform-path (TERRAFORM_PATH)` - (default: `""`) The local path to a terraform
  binary to use.
- `--terraform-version (TERRAFORM_VERSION)` - (default: `""`) The version of terraform to
  use. The applier will install the requested release when it starts up. If you
  don't specify an explicit version, it will choose the latest available
  one. Ignored if `TERRAFORM_PATH` is set.
- `--set-git-ssh-command-global-env (SET_GIT_SSH_COMMAND_GLOBAL_ENV)` - (default: `false`) If set GIT_SSH_COMMAND env will be set as global env for all modules. This ssh command will be used by modules during terraform init to pull private remote modules.
- `--git-ssh-key-file (GIT_SSH_KEY_FILE)` - (default: `/etc/git-secret/ssh`) The path to git ssh key which will be used to setup GIT_SSH_COMMAND env.
- `--git-ssh-known-hosts-file (GIT_SSH_KNOWN_HOSTS_FILE)` - (default: `/etc/git-secret/known_hosts`) The local path to the known hosts file used to setup GIT_SSH_COMMAND env.
- `--git-verify-known-hosts (GIT_VERIFY_KNOWN_HOSTS)` - (default: `true`) The local path to the known hosts file used to setup GIT_SSH_COMMAND env.
- `--controller-runtime-env (CONTROLLER_RUNTIME_ENV)` - (default: `""`) The comma separated list of ENVs which will be passed from controller to all terraform run process. The envs should be set on the controller.
- `--cleanup-temp-dir` - (default: `false`) If set, the contents of the OS temporary directory and `/src` will be removed. This can help removing redundant terraform binaries and avoiding the directories growing in size with every restart.

---

- `--disable-pr-planner (DISABLE_PR_PLANNER)` - (default: `false`) Disable PR planner feature across all modules
- `--pr-planner-interval (PR_PLANNER_INTERVAL)` - (default: `300`) The inverval at which terraform-applier polls Github for any open PRs.
- `--pr-planner-webhook-port (PR_PLANNER_WEBHOOK_PORT)` - (default: `":8083"`) Port to listen to for incoming Github webhooks
- `--github-token (GITHUB_TOKEN)` - (default: `""`) Github API personal access token that allows requesting information about open Pull Requests and post comments to these PRs.  
  Example permissions: `Read` access to metadata and contents, `Read and Write` access to issues, and pull requests.
- `--github-webhook-secret (GITHUB_WEBHOOK_SECRET)` - (default: `""`) User-defined secret that will be used to sign and authorise the incoming webhooks.  
  Example Github webhook settings:
  - Payload URL: `https://teerraform-applier.foo.bar/github-events`
  - Content Type: `application/json`
  - Secret: `<GITHUB_WEBHOOK_SECRET>`
  - Enable SSL verification: `true`
  - Events: `Issue comments`, `Pull requests`
  - Active: `true`

---

- `--module-label-selector (MODULE_LABEL_SELECTOR)` - (default: `""`) If present controller will only watch and process modules with this label.
  Env value string should be in the form of 'label-key=label-value'. if multiple terraform-applier is running in same cluster
  and if any 1 of them is in cluster scope mode then this env `must` be set otherwise it will watch ALL modules and interfere
  with other controllers run.
- `--watch-namespaces (WATCH_NAMESPACES)` - (default: `""`) if set controller will only watch given namespaces for modules. it will operate
  in namespace scope mode and controller will not need any cluster permissions. if `label selector` also set then it will
  only watch modules with selector label in a given namespace.
- `--leader-elect (LEADER_ELECT)` - (default: `false`) Enable leader election for controller manager. Enabling this will ensure there is only one active controller manager.
- `--election-id (ELECTION_ID)` - (default: `auto generated`) it determines the name of the resource that leader election will use for holding the leader lock. if multiple controllers are running with same label selector and watch namespace value then they belong to same stack. if election enabled, ELECTION_ID needs to be unique per stack. If this is not unique to the stack then only one stack will be working concurrently. if not set value will be auto generated based on given label selector and watch namespace value.

---

- `--log-level (LOG_LEVEL)` - (default: `INFO`) `TRACE|DEBUG|INFO|WARN|ERROR`, case insensitive.
- `--webserver-bind-address` - (default: `8080`) The address the web server binds to.
- `--metrics-bind-address` - (default: `8081`) The address the metric endpoint binds to.
- `--health-probe-bind-address` - (default: `8082`) The address the probe endpoint binds to.

---

- `(VAULT_ADDR)` - (default: `""`) The Address of the Vault server expressed as a URL and port
- `(VAULT_CACERT)` - (default: `""`) The path to a PEM-encoded CA certificate file.
- `(VAULT_CAPATH)` - (default: `""`) The Path to a directory of PEM-encoded CA certificate files on the local disk.
- `--vault-aws-secret-engine-path (VAULT_AWS_SEC_ENG_PATH)` - (default: `/aws`) The path where AWS secrets engine is enabled.
- `--vault-gcp-secret-engine-path (VAULT_GCP_SEC_ENG_PATH)` - (default: `/gcp`) The path where GCP secrets engine is enabled.
- `--vault-kube-auth-path (VAULT_KUBE_AUTH_PATH)` - (default: `/auth/kubernetes`) The path where kubernetes auth method is mounted.

---

- `--oidc-callback-url (OIDC_CALLBACK_URL)` - (default: `""`) The callback url used for OIDC auth flow, this should be the terraform-applier url.
- `--oidc-client-id (OIDC_CLIENT_ID)` - (default: `""`) The client ID of the OIDC app.
- `--oidc-client-secret (OIDC_CLIENT_SECRET)` - (default: `""`) The client secret of the OIDC app.
- `--oidc-issuer (OIDC_ISSUER)` - (default: `""`) The url of the IDP where OIDC app is created.

**If `OIDC Issuer` is not set then web server will skip authentication and all `force run` requests will be allowed.**

## Policy enforcement

Terraform-applier evaluates each plan against OPA policies by shelling out to
the [conftest](https://github.com/open-policy-agent/conftest) CLI binary for
behavioral parity with local `conftest test` runs.

Policies are split into two independent tiers:

- **hard_deny** - unconditional. Any violation blocks the run and is never bypassable.
- **soft_deny** - conditional. A violation blocks apply until an admin overrides.

### Policy configuration

Policies are configured globally on the controller via the `policies` key of
the config file:

```yaml
policies:
  namespace: main # optional, defaults to main (conftest --namespace)
  hard_deny:
    - /path/to/policies/hard
  soft_deny:
    - /path/to/policies/soft
  data: # optional conftest --data dirs
    - /path/to/data
```

### Policy conventions

Policies are conftest-compatible Rego, so the same bundle works locally:

- `package main` (configurable via `namespace`), `import rego.v1`, and a `deny`
  rule that is a set of objects `{"rule": "...", "msg": "..."}`. String-valued
  extra fields pass through to the violation's `metadata` verbatim (conftest
  adds `query`).
- `warn` rules are advisory: surfaced as warnings, never blocking.

### Behavior

- hard_deny violation -> module state `Policy_Violation` / reason
  `HardDenyViolation`; the run fails and can never be bypassed.
- soft_deny violation -> module state `Override_Required` / reason
  `SoftDenyViolation`; apply is blocked until an admin override. Plan-only runs
  report them as advisory.
- An override is only honored when pinned to the commit being run
  (`Request.OverriddenHash` matches the running commit); stale or CRD-injected
  overrides are ignored. The actor and reason are recorded on the run's request.

## Kube backend

For modules using kubernetes backend or provider, ideally module should be using its own SA's token (terraform-applier-delegate-token) for authentication with kube cluster and not depend on default in cluster config of controller's SA but kube provider ignores `host` and `token` backend attributes if kube config is not set. [related issue](https://github.com/hashicorp/terraform/issues/31275)

controller creates a kube config at temp location and sets `KUBE_CONFIG_PATH` ENV for the module. this generated config contains server URL as well as cluster CA cert.
since `KUBE_CONFIG_PATH` is already set module just need to set `namespace` and `token`. token can be passed as ENV `KUBE_TOKEN`. [doc](https://developer.hashicorp.com/terraform/language/settings/backends/kubernetes)

```yaml
apiVersion: terraform-applier.uw.systems/v1beta1
kind: Module
metadata:
  name: hello-kube
spec:
  backend:
    - name: namespace
      value: sys-hello-kube
  env:
    - name: KUBE_TOKEN
      valueFrom:
        secretKeyRef:
          name: terraform-applier-delegate-token
          key: token
```

## Vault integration

terraform-applier supports fetching (generating) secrets for AWS & GCP Secrets from the vault.
Only kubernetes auth method is supported using module's delegated service account's jwt (secret:terraform-applier-delegate-token) for vault login.
For AWS creds given `vaultRole` will be used as `authRole` and in GCP it will be name of the `roleset` or `account`.
For GCP only [OAuth2 access token](https://developer.hashicorp.com/vault/docs/secrets/gcp#access-tokens) is supported.
[access-token are better then keys for frequent repetitive tasks.](https://developer.hashicorp.com/vault/docs/secrets/gcp#access-tokens-vs-service-account-keys)

```yaml
spec:
  vaultRequests:
    # If aws specified, controller will request AWS creds from vault and set
    # AWS_ACCESS_KEY_ID, AWS_SECRET_ACCESS_KEY and AWS_SESSION_TOKEN envs during
    # terraform run.
    aws:
      # VaultRole Specifies the name of the vault role to generate credentials against.
      vaultRole: dev_aws_some-vault-role

      # Must be one of iam_user, assumed_role, or federation_token.
      credentialType: assumed_role

      # The ARN of the role to assume if credential_type on the Vault role is assumed_role.
      # Optional if the Vault role only allows a single AWS role ARN.
      roleARN: arn:aws:iam::00000000:role/sys-tf-applier-example

    # If gcp specified, controller will request OAuth2 access token and
    # sets GOOGLE_OAUTH_ACCESS_TOKEN envs during terraform runs
    # one of roleset, staticAccount or impersonatedAccount must be set
     gcp:
       # roleset Specifies the name of an roleset with secret type access_token
       # to generate access_token under.
       roleset: gcp_proj_roleset

       # staticAccount Specifies the name name of the static account with secret
       # type access_token to generate access_token under.
       staticAccount: gcp_proj_static-account

       # impersonatedAccount Specifies the name of the impersonated account to
       # generate access_token under.
       impersonatedAccount: gcp_proj_impersonate-account

```

### Vault CA Reload

terraform-applier support hot reload of vault CA cert for secure communication.
CA is updated before making vault API Calls. Following envs are supported.

- `VAULT_CACERT`: value should be path to a PEM-encoded certificate file or bundle.
  Takes precedence over CACertificate and CAPath.

- `VAULT_CAPATH`: value should be path to a directory populated with PEM-encoded certificates.

- `VAULT_CAURL`: value should be URL which returns a PEM-encoded certificate or bundle as body.
  Takes precedence over CAPath.

## Monitoring

### Metrics

terraform-applier exports Prometheus metrics. The metrics are available on given metrics port at `/metrics`.

In addition to the [controller-runtime](https://book.kubebuilder.io/reference/metrics-reference.html) default metrics, the following custom metrics are included:

- `terraform_applier_module_info`- (tags: `module`,`namespace`, `state`, `reason`) A Gauge that captures the current information about module including status
- `terraform_applier_module_run_count` - (tags: `module`,`namespace`, `run_type`, `success`) A Counter for each module that has had a terraform run attempt over the lifetime of
  the application, incremented with each apply attempt and tagged with the result of the run (`success=true|false`)
- `terraform_applier_module_run_duration_seconds` - (tags: `module`,`namespace`, `run_type`, `success`) A Summary that keeps track of the durations of each terraform run for
  each module, tagged with the result of the run (`success=true|false`)
- `terraform_applier_module_last_run_success` - (tags: `module`,`namespace`, `run_type`) A `Gauge` which
  tracks whether the last terraform run for a module was successful.
- `terraform_applier_module_last_run_timestamp` - (tags: `module`,`namespace`,`run_type`) A Gauge that captures the Timestamp of the last module run.
- `terraform_applier_git_last_mirror_timestamp` - (tags: `repo`) A Gauge that captures the Timestamp of the last successful git sync per repo.
- `terraform_applier_git_mirror_count` - (tags: `repo`,`success`) A Counter for each repo sync, incremented with each sync attempt and tagged with the result (`success=true|false`)
- `terraform_applier_git_mirror_latency_seconds` - (tags: `repo`) A Summary that keeps track of the git sync latency per repo.

## Github Actions

`terraform-applier` provides github action to [trigger runs on managed modules](.github/actions/trigger-run/action.yaml).
`action` uses kubernetes API calls to trigger runs, For authentication it uses service account
token with access to the modules.

The [ci-rbac](manifests/base/ci-rbac) base can be imported in namespace to provide min required permission
to trigger runs on any modules in the namespace.
base will create `terraform-applier-ci` service account and corresponding secret.

Import `ci-rbac` base to create required sa and secret

```yaml
apiVersion: kustomize.config.k8s.io/v1beta1
kind: Kustomization

resources:
  - github.com/utilitywarehouse/terraform-applier//manifests/base/ci-rbac?ref=master
```

To get the bearer token you can find the Secret in k8s.
this token should be added to `Repository secrets` of the repo.

```sh
kubectl --context <environment> -n <namespace> get secrets terraform-applier-ci-token -o json | jq -r '.data.token' | base64 -d
```

### Github Workflow

Following workflow will trigger apply run on `hello` module from `default` namespace
on push to `master` branch.

```yaml
name: trigger-terraform-run

on:
  push:
    branches:
      - master
      - main

jobs:
  trigger-terraform-run:
    runs-on: ubuntu-latest # or internal runner if k8s is on private network
    steps:
      - name: Trigger Terraform Apply
        uses: utilitywarehouse/terraform-applier/.github/actions/trigger-run@master
        env:
          # The address and port of the Kubernetes API server (required)
          TFA_K8S_API_SERVER: https://k8s-api-server-url

          # Bearer token for authentication to the API server (required)
          # if ci base is used then this is the token from 'terraform-applier-ci-token' secret
          TFA_K8S_TOKEN: ${{ secrets.K8S_TOKEN }}

          # The namespace of the module (required)
          TFA_NAMESPACE: default

          # The name of the module to trigger run (required)
          TFA_MODULE: hello

          # Type of the run to trigger valid options are 'ForcedApply' or 'ForcedPlan'.
          # (optional) default: ForcedApply
          TFA_RUN_TYPE: ForcedApply

          # Allow insecure server connections (optional)
          # default: false
          TFA_INSECURE: true
```
