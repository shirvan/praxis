# Security Policy

## Supported version

Praxis currently has one supported product contract: the mutable `alpha`
release and image tag. Security fixes are applied directly to `main` and then
published by advancing `alpha`; numbered and `latest` releases are not
supported.

## Reporting a vulnerability

Please report suspected vulnerabilities privately through GitHub's
**Security** tab by selecting **Report a vulnerability**. Do not open a public
issue for an undisclosed vulnerability and do not include secrets, credentials,
or customer data in a report.

Include the affected component, a minimal reproduction, the impact you
observed, and any suggested mitigation. You should receive an acknowledgement
within three business days. We will coordinate validation, remediation, and
disclosure with you through the private advisory.

## Scope and safe research

Good-faith testing against infrastructure and AWS accounts you own or have
explicit permission to use is welcome. Do not test against other users,
degrade shared services, access data that is not yours, or publish exploit
details before a fix is available.

For operational hardening and the current trust boundaries, see
[`docs/OPERATORS.md`](docs/OPERATORS.md) and [`docs/AUTH.md`](docs/AUTH.md).
