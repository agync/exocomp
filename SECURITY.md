# Security policy

## Supported versions

exocomp is currently on the pre-1.0 `0.x` release line ([Decision 0022](docs/decisions/0022-pre-1.0-release-line.md)).

| Release line | Supported |
|---|---|
| Latest `0.x` minor | Yes (fixes land on `main` and ship in the next `0.x` release) |
| Older `0.x` minors | No backports |

## Reporting a vulnerability

Report security vulnerabilities privately through GitHub Security Advisories:

- https://github.com/agync/exocomp/security/advisories

Please do not open a public issue or pull request for an undisclosed vulnerability. Include the affected version or commit SHA, minimal reproduction steps, and observed vs. expected behavior.

## Security posture and documentation

- [Threat model](docs/security/threat-model.md) — trust boundaries, considered adversaries, the `T1`–`T37` threat catalog, and accepted residuals.
- [Bill of materials](docs/sbom/bill-of-materials.md) — compiled Go dependencies and pinned external tools (`packaging/MANIFEST.json`).
- [Single operational trust domain](docs/decisions/0028-single-trust-domain-and-solo-default.md) — exocomp serves one solo operator or one co-equal small ops team per instance; multi-tenant isolation between mutually untrusted teams is out of scope (run separate instances).

## Support posture

exocomp is licensed under the [Apache License 2.0](LICENSE) and is community-supported on a best-effort basis, with no warranty or commercial SLA.
