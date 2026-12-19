[![CI](https://github.com/projectsveltos/drift-detection-manager/actions/workflows/main.yaml/badge.svg)](https://github.com/projectsveltos/drift-detection-manager/actions)
[![OpenSSF Scorecard](https://api.securityscorecards.dev/projects/github.com/projectsveltos/drift-detection-manager/badge)](https://scorecard.dev/viewer/?uri=github.com/projectsveltos/drift-detection-manager)
[![CodeQL](https://github.com/projectsveltos/drift-detection-manager/actions/workflows/codeql.yaml/badge.svg)](https://github.com/projectsveltos/drift-detection-manager/actions/workflows/codeql.yaml)
[![Release](https://img.shields.io/github/v/release/projectsveltos/drift-detection-manager)](https://github.com/projectsveltos/drift-detection-manager/releases)
[![License](https://img.shields.io/badge/license-Apache-blue.svg)](LICENSE)
[![Slack](https://img.shields.io/badge/join%20slack-%23projectsveltos-brighteen)](https://join.slack.com/t/projectsveltos/shared_invite/zt-1hraownbr-W8NTs6LTimxLPB8Erj8Q6Q)
[![LinkedIn](https://custom-icon-badges.demolab.com/badge/LinkedIn-0A66C2?logo=linkedin-white&logoColor=fff)](https://www.linkedin.com/company/projectsveltos/)
[![X URL](https://img.shields.io/twitter/url/https/twitter.com/projectsveltos.svg?style=social&label=Follow%20%40projectsveltos)](https://x.com/projectsveltos)

👋 Welcome to **Projectsveltos**!

<div align="center">

| 🌐 Website | 📚 Documentation | 📅 Book a Demo | 💼 Enterprise Support | 🏢 Adopters |
|:---:|:---:|:---:|:---:|:---:|
| [Visit](https://website.projectsveltos.io) | [Get Started](https://projectsveltos.github.io/sveltos/) | [Schedule 30 min](https://cal.com/gianluca-mardente-nuclsu/30min) | [Contact Us](mailto:gianluca@projectsveltos.io) | [View List](https://github.com/projectsveltos/adopters/blob/main/ADOPTERS.md) |

</div>

# Sveltos

<p align="center">
  <img src="https://raw.githubusercontent.com/projectsveltos/sveltos/main/docs/assets/logo.png" width="200">
  <img src="https://raw.githubusercontent.com/projectsveltos/sveltos/main/docs/assets/mascott/admiral-sveltopus-fleet-whitebg.png" width="220" alt="Admiral Sveltopus, the Sveltos mascot">
</p>

Please refer to sveltos [documentation](https://projectsveltos.github.io/sveltos/).

## Configuration drift detection in action

Sveltos can automatically detect drift between the desired state, defined in the management cluster, and the actual state of your clusters, and recover from it.

Drift detection is enabled by setting the `syncMode` of a ClusterProfile or Profile to `ContinuousWithDriftDetection`.

<p align="center">
  <img alt="Configuration drift recovery" src="https://github.com/projectsveltos/demos/blob/main/configuration_drift/reconcile_configuration_drift.gif" width="600"/>
</p>

Drift detection manager is a Sveltos micro service in charge of detecting configuration drift. It watches the resources Sveltos deployed (Helm releases and resources). When one of them is changed outside of Sveltos, it reports the drift to the management cluster through a [ResourceSummary](https://github.com/projectsveltos/libsveltos/blob/main/api/v1beta1/resourcesummary_type.go). Sveltos then syncs the resource back to its expected state.

## Sveltos Enterprise features

This repository contains the open source drift-detection-manager. Two features are available only in the Sveltos Enterprise build of drift-detection-manager, and require a valid Sveltos Enterprise license:

1. serving several clusters from one drift-detection-manager (`--group-config-map`);
2. restricting the namespaces watched, so a narrow RBAC is enough (`--watch-namespaces`).

With this open source build, `--watch-namespaces` is ignored (all namespaces are watched) and `--group-config-map` makes drift-detection-manager exit with an error saying a premium feature is required.

## Contributing

❤️ Your contributions are always welcome! If you want to contribute, have questions, noticed any bug or want to get the latest project news, you can connect with us in the following ways:

1. Open a bug/feature enhancement on github [![contributions welcome](https://img.shields.io/badge/contributions-welcome-brightgreen.svg?style=flat)](https://github.com/projectsveltos/drift-detection-manager/issues)
2. Chat with us on the Slack in the #projectsveltos channel [![Slack](https://img.shields.io/badge/join%20slack-%23projectsveltos-brighteen)](https://join.slack.com/t/projectsveltos/shared_invite/zt-1hraownbr-W8NTs6LTimxLPB8Erj8Q6Q)
3. [Contact Us](mailto:support@projectsveltos.io)

## License

Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
