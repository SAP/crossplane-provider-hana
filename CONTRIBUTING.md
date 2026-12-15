# Contributing

## Code of Conduct

All members of the project community must abide by the [SAP Open Source Code of Conduct](https://github.com/SAP/.github/blob/main/CODE_OF_CONDUCT.md).
Only by respecting each other we can develop a productive, collaborative community.
Instances of abusive, harassing, or otherwise unacceptable behavior may be reported by contacting [a project maintainer](REUSE.toml).

## Engaging in Our Project

We use GitHub to manage reviews of pull requests.

* If you are a new contributor, see: [Steps to Contribute](#steps-to-contribute)

* Before implementing your change, create an issue that describes the problem you would like to solve or the code that should be enhanced. Please note that you are willing to work on that issue.

* The team will review the issue and decide whether it should be implemented as a pull request. In that case, they will assign the issue to you. If the team decides against picking up the issue, the team will post a comment with an explanation.

## Steps to Contribute

Should you wish to work on an issue, please claim it first by commenting on the GitHub issue that you want to work on. This is to prevent duplicated efforts from other contributors on the same issue.

If you have questions about one of the issues, please comment on them, and one of the maintainers will clarify.

Fork `SAP/crossplane-provider-hana` and create a topic branch in your fork. Everyone uses a fork, including provider developers and repository admins. Commit your change, push the branch to your fork and open a pull request against `main` in `SAP/crossplane-provider-hana`.

## Contributing Code or Documentation

You are welcome to contribute code in order to fix a bug or to implement a new feature that is logged as an issue.

The following rule governs code contributions:

* Contributions must be licensed under the [Apache 2.0 License](./LICENSE).
* Due to legal reasons, contributors will be asked to accept a Developer Certificate of Origin (DCO) when they create the first pull request to this project. This happens in an automated fashion during the submission process. SAP uses [the standard DCO text of the Linux Foundation](https://developercertificate.org/).
* Contributions must follow our [guidelines on AI-generated code](https://github.com/SAP/.github/blob/main/CONTRIBUTING_USING_GENAI.md) in case you are using such tools.

## Roles

- Contributors open pull requests from their forks. Anyone can contribute.
- Provider developers maintain the provider. They approve E2E runs, review and merge pull requests, and publish releases.
- Repository admins are provider developers who also own the CI and build files listed in [CODEOWNERS](.github/CODEOWNERS) and create maintenance branches.

## Pull request checks and reviews

The installed Renovate app can open PRs from its `renovate/*` branches in this repository against `main`. Its changes go through the same reviews and checks.

PRs that change only Markdown or MDX files skip E2E. For other changes, a provider developer reviews the code at the commit SHA shown in Actions, then approves `pr-e2e-approval`. E2E then runs with the HANA test binding from `pr-e2e-no-approval` for that commit. Provider developers may approve E2E for their own pull requests. A new push needs a new E2E approval.

Provider developers can run E2E on `main` with [E2E Test](https://github.com/SAP/crossplane-provider-hana/actions/workflows/run-e2e.yaml). These runs and the E2E tests started by the Release workflow use `pr-e2e-no-approval` on `main`.

A provider developer can merge once the branch is up to date, required checks pass and the required PR reviews are in. The latest reviewable push needs approval from someone other than the person who pushed it. Changes to files listed in [CODEOWNERS](.github/CODEOWNERS) also need review from a repository admin.

## Publishing a release

Provider developers can dispatch [Publish Release Candidate](https://github.com/SAP/crossplane-provider-hana/actions/workflows/release-candidate.yaml) or [Release](https://github.com/SAP/crossplane-provider-hana/actions/workflows/release.yaml) in GitHub Actions from `main`. For a final release, enter the version in `nextVersion`, for example `v1.2.3`. A release reviewer other than the requester checks the source commit, version and registry, then approves the `release` environment before the workflow publishes. The final release also creates the version tag and GitHub release after approval.

## Issues and Planning

* We use GitHub issues to track bugs and enhancement requests.

* Please provide as much context as possible when you open an issue. The information you provide must be comprehensive enough to reproduce that issue for the assignee.
