# Security policy

## Supported versions

statecairn has no release yet. From the first release on, only the latest release is supported.

statecairn is a personal, experimental project maintained by one person. Reports are handled on a best-effort basis: there is no promised response time, and a fix may take time or may not come.

## Reporting a vulnerability

**Do not report vulnerabilities in public issues, pull requests or discussions.**

Use GitHub's private vulnerability reporting: open the repository's "Security" tab and choose "Report a vulnerability".

Please include:

- The part affected (the API, the runner, the GitHub integration, and so on) and the commit or version
- Steps to reproduce
- The impact you expect
- No real secrets (tokens, state, keys and the like). Replace them with dummy values where needed

## Response times

This project is run by one person, so the following are targets, not promises.

- Acknowledgement: within 7 days
- First assessment (severity, and whether it will be fixed): within 14 days
- Fix and disclosure: depending on the severity. The timing of disclosure is agreed with the reporter

## Out of scope

- Vulnerabilities in software or services other than statecairn, such as Terraform itself, Terraform providers, GitHub or AWS. Report them to their providers
- Risks that [`docs/security/threat-model.md`](docs/security/threat-model.md) explicitly accepts as residual (for example, user code running in a runner taking out the information that its run received). A report is in scope, however, when the impact goes beyond what the document describes

## Security by design

Threats and their mitigations are described in [`docs/security/threat-model.md`](docs/security/threat-model.md) (in Japanese).
