<p align="center">
  <img src="docs/images/statecairn-logo.png" alt="statecairn" width="360">
</p>

# statecairn

English | [日本語](README.ja.md)

> **This is an unofficial, independent project. It is not affiliated with, endorsed by, or sponsored by HashiCorp, Inc. or IBM.**
> **本プロジェクトは個人による非公式のプロジェクトであり、HashiCorp, Inc. および IBM とは一切関係がありません。両社の承認や支援も受けていません。**

statecairn is a small, self-hosted platform for Terraform state and runs that the Terraform CLI can use through its `cloud` block.

> **A personal, experimental project.** statecairn is an unfinished experiment by one person, made to see how far a small, reviewable codebase can go. It has not been proven in production use, and it comes with no support and no promise of maintenance or security fixes. Issues and pull requests may not be answered. It is published to be read, tried and learned from; if you consider it for real infrastructure, keep in mind that it handles your state and your cloud credentials.

## At a glance

Point the `cloud` block at statecairn, and `terraform plan` runs on a runner in your cluster:

```hcl
terraform {
  cloud {
    hostname     = "statecairn.example.com"
    organization = "example-org"
    workspaces {
      name = "app-prod"
    }
  }
}
```

```console
$ terraform plan
Running plan in HCP Terraform. Output will stream here. Pressing Ctrl-C
will stop streaming the logs, but will not stop the plan running remotely.

Preparing the remote plan...

To view this run in a browser, visit:
https://statecairn.example.com/app/example-org/app-prod/runs/run-K3UpxP05WhxAkHb9

Waiting for the plan to start...

statecairn: this workspace requires the dependency lock file (.terraform.lock.hcl) in the working directory: terraform init runs with -lockfile=readonly. Commit the lock file that terraform init writes, with the checksums of the runners' platforms (linux_amd64, linux_arm64)
Initializing the backend...

Successfully configured the backend "local"! Terraform will automatically
use this backend unless the backend configuration changes.

Initializing provider plugins...
- terraform.io/builtin/terraform is built in to Terraform

Terraform has been successfully initialized!

Terraform used the selected providers to generate the following execution
plan. Resource actions are indicated with the following symbols:
  + create

Terraform will perform the following actions:

  # terraform_data.bucket will be created
  + resource "terraform_data" "bucket" {
      + id     = (known after apply)
      + input  = "example-logs"
      + output = (known after apply)
    }

  # terraform_data.queue will be created
  + resource "terraform_data" "queue" {
      + id     = (known after apply)
      + input  = "example-events"
      + output = (known after apply)
    }

Plan: 2 to add, 0 to change, 0 to destroy.

Changes to Outputs:
  + bucket = (known after apply)
```

A run that applies waits for approval in the web UI. The approver sees the plan log and the SHA-256 of the configuration that will be applied on the same page:

<p align="center">
  <img src="docs/images/ui-run.png" alt="The run page: a planned run that needs one approval from the team approvers, with Approve and Reject buttons, the SHA-256 of the configuration and the plan log" width="800">
</p>

The workspaces of an organization, with their projects, tags and latest runs:

<p align="center">
  <img src="docs/images/ui-workspaces.png" alt="The workspace list of example-org: four workspaces in the projects Applications and Network, with env tags, remote execution and the status of their latest runs" width="800">
</p>

The output above is from a real `terraform plan` (Terraform 1.17.1) against statecairn, with the host name replaced. The screenshots show sample data.

## Concept

statecairn is for teams that want to use the `cloud` block on infrastructure they run themselves, and that prefer a small system they can review as a whole to a complete one. Most design choices follow from three ideas.

### 1. A small web surface; administration stays off the network

- Only what users need is exposed: the API that the Terraform CLI uses, the GitHub webhook, and a web UI. The CLI routes and the webhook route can be put behind separate ingresses.
- The web UI is mainly for reading workspaces, runs, logs and variables. The only changes it can make are run actions (approve, confirm, discard), starting a run on the latest push to a GitHub-linked workspace's tracked branch, workspace tags, and, for a project's administrators, linking workspaces to repositories that the project's own GitHub App can reach and choosing which events the project's notifications send. Pages are rendered on the server, and only the log page runs JavaScript.
- Administration has no HTTP API and no web form. Teams and roles, tokens, approval policies, links between workspaces and GitHub repositories, drift checks, runner scopes and limits are all set with `statecairn-api` subcommands, run from an operator's terminal that can reach the database. Every change is written to the audit log.
- Runs execute in a disposable Kubernetes Job in a separate namespace. The API Pod has no permission to change your cloud resources.

### 2. Few dependencies

- The code is Go, mostly the standard library. The Kubernetes and GitHub APIs are called directly with `net/http`, and the UI is embedded static HTML with no frontend build.
- Only three external modules are allowed, each approved and recorded with its reason in [`docs/about/dependencies.md`](docs/about/dependencies.md):
  - the Postgres driver (pgx)
  - ProtonMail/go-crypto, only to check the signatures of Terraform releases when an operator registers a version
  - parts of the AWS SDK for Go v2 (KMS, S3 and STS), imported by a single package. Tests check these boundaries.
- Cryptography uses only Go's standard `crypto` packages.

### 3. Fewer targets, simpler decisions

statecairn supports one choice for each part, so that there is less to consider, test and keep secure.

- **CLI:** Terraform only, for the versions listed in [`docs/reference/compat-matrix.md`](docs/reference/compat-matrix.md). OpenTofu is not supported.
- **VCS:** github.com through a GitHub App. GitHub Enterprise Server and other VCS hosts are not supported.
- **Platform:** AWS EKS with RDS Postgres, KMS and S3. AWS credentials come from EKS Pod Identity; static access keys are not allowed. A single-node k3s cluster for a home or small organization is also supported, and still uses KMS and S3.

## What you trust, and what it costs

statecairn defends against the users of its teams and against the Internet. It does not defend against the people and services below; read this before you decide whether it fits. The details, and the risks that remain, are in the [threat model](docs/about/threat-model.md) (§2 and §7).

### What you trust

The diagram sums up the table below. Arrows show where data flows.

```mermaid
flowchart LR
  subgraph protect["Defended against"]
    USERS["Users of the teams"]
    NET["The Internet"]
  end
  subgraph sc["statecairn"]
    API["API and web UI"]
    RUN["Runner<br/>(a Job per run)"]
  end
  subgraph partial["Trusted within limits"]
    GH["GitHub<br/>trusted for sign-in and signed webhooks<br/>not for write access to a repository"]
    CF["Cloudflare (k3s only)<br/>webhook paths only"]
    SLACK["Slack<br/>gets names and states only"]
    HC["HashiCorp's releases<br/>checked by signature and hash"]
  end
  subgraph trusted["Trusted, not defended against"]
    AWS["AWS<br/>KMS, STS, S3, RDS"]
    OPS["Kubernetes and AWS operators"]
    OWNER["Organization owners"]
  end
  USERS -->|"terraform CLI and web UI<br/>limited by tokens and roles"| API
  NET -.->|webhooks only| CF --> API
  GH -->|sign-in, webhooks| API
  API -->|notifications| SLACK
  HC -->|Terraform, providers| RUN
  sc --> AWS
```

| Who or what | What they can do | What statecairn does about it |
|---|---|---|
| AWS (KMS, STS, S3, RDS) | Everything that runs on it | Relied on as the platform. State is encrypted with KMS keys managed apart from the database |
| Your Kubernetes and AWS operators | Read the Secrets, create the runners' ServiceAccounts and IAM roles | Trusted, and not defended against. statecairn holds no permission to create IAM roles |
| The organization's owners | Everything in statecairn | Administration runs only from a terminal that reaches the database, and is audited |
| GitHub | Sign-in, team membership, signed webhooks | Trusted for who a user is. **Write access to a repository is not trusted**: pull requests from forks are refused, and branch protection is recommended for the branches that are applied |
| Slack (if you use notifications) | Sees workspace names, run states and links | The webhook URLs are kept as secrets; no logs, messages or variable values are sent |
| Cloudflare (k3s only, for webhooks) | Sees the webhook bodies | Only the webhook paths are forwarded |
| HashiCorp's releases | Terraform and the providers run your code | Terraform's signature and hash are checked when a version is registered; providers are checked against the lock file |

### What it costs

Each of these makes statecairn less convenient on purpose.

| Trade-off | Why | What you can do instead |
|---|---|---|
| No prebuilt container images or binaries | Images that are published must be rebuilt for every fix in their packages, and redistributing them brings license obligations (sources and notices of GPL and other packages) | Build both images from a release tag with `deploy/release/build.sh` (a few minutes each) and push them to your registry, or load them into the k3s node |
| No Helm chart | Plain YAML with kustomize adds no dependency, and the whole deployment can be read | Copy an overlay from `deploy/` |
| Roles, approval policies and `-auto-approve` cannot be changed through the API or the UI, and the `tfe` provider is not supported | A single leaked token must not be able to change permissions | Keep them in a settings file and apply it with `config-apply` |
| An operator creates a ServiceAccount and IAM roles for each new project | The API Pod has no permission to change AWS | `runner-service-accounts -organization NAME -json` feeds a Terraform `for_each` |
| A workspace linked to a repository cannot be applied from the CLI | Only merged code is applied | Merge, or start a run from the UI on the latest push |
| Plans of pull requests from forks are refused | Code from outside could run with the plan role | None |
| A provider lock file is required | Providers are checked against known hashes | `set-provider-lock -required false` for a workspace that cannot have one |
| API tokens expire (users: 30 days by default, 90 at most) | A leaked token stops working | `terraform login` again |
| No static AWS access keys | Keys that never expire are not created | EKS Pod Identity, or web identity on k3s |

## Status

**An unfinished, personal experiment; there is no release yet.** The following are implemented:

- Discovery, authentication, organizations, projects and workspaces (`terraform init` with a `cloud` block)
- State storage for local execution, with locking. State is encrypted with KMS envelope encryption
- Remote execution (`plan` and `apply`) in a disposable Kubernetes Job per run, with log streaming and confirmation
- Workspace variables, approval policies, and a GitHub App integration (plans on pull requests, applies on merge, and scheduled drift checks that plan the latest push)
- A web UI to browse workspaces, runs, logs and variables, to approve, confirm or discard runs, and to start a run on the latest push to a GitHub-linked workspace

Remote execution and the GitHub integration have not yet been verified in a real EKS environment. Compatibility is judged by tests that run the real `terraform` binary; the versions covered are listed in [`docs/reference/compat-matrix.md`](docs/reference/compat-matrix.md).

**Known limitation:** in remote runs, modules from private Git repositories can be installed only from GitHub repositories registered for the organization (`statecairn-api add-module-repo`); modules from public Git repositories can be installed from anywhere over HTTPS.

## Documentation

The documents for operators and users are written in Japanese. Design notes and review records are kept outside this repository.

- Documentation index (in Japanese): [`docs/README.md`](docs/README.md)
- Compatibility research: [`docs/reference/compat-matrix.md`](docs/reference/compat-matrix.md)
- Threat model: [`docs/about/threat-model.md`](docs/about/threat-model.md)
- Deploying to EKS: [`docs/install/kubernetes.md`](docs/install/kubernetes.md)
- Incident response: [`docs/operate/incident-response.md`](docs/operate/incident-response.md)
- Database backups and restore: [`docs/operate/db-restore.md`](docs/operate/db-restore.md)
- Getting started (for users): [`docs/use/getting-started.md`](docs/use/getting-started.md)
- Roles and `terraform init` (for users): [`docs/use/roles.md`](docs/use/roles.md)
- Managing settings, roles and variables from a file: [`docs/admin/config-as-code.md`](docs/admin/config-as-code.md)

## Goals

- The Terraform CLI's `cloud` block (`organization` and `workspaces { name | tags | project }`) works as it is, without changes. Compatibility is checked with tests that use the real `terraform` binary.
- Organizations, projects, workspaces, state, runs (plan and apply), variables, approvals and a GitHub App integration.
- The size of a small or medium organization, with tens of teams. This is a design target; it has not been tested at that scale.

## Non-goals

- Reproducing every feature of HCP Terraform or Terraform Enterprise.
- Supporting OpenTofu, GitHub Enterprise Server, other VCS hosts, or other clouds for state encryption and storage.
- Managing statecairn itself through a web UI or an HTTP API.
- Offering statecairn as a hosted service to other organizations. For Terraform's license, see [`docs/about/terraform-license.md`](docs/about/terraform-license.md).

## Trademarks

Terraform, HCP Terraform and Terraform Enterprise are trademarks of HashiCorp, Inc. This project uses these names only to describe compatibility, never as product names.

## Security

To report a vulnerability, see [`SECURITY.md`](SECURITY.md). Do not report it in a public issue.

## License

[Apache License 2.0](LICENSE)

statecairn neither bundles nor distributes Terraform. At run time it downloads the versions an operator has registered from the official release site (or a mirror of it), and checks their signatures and hashes before use. Terraform's own license (BUSL-1.1) applies to Terraform separately from statecairn's license.
