# Security

## Report a vulnerability

Please don't describe it in a public issue, discussion or pull request.

Report it privately on GitHub: open the
[Security tab](https://github.com/Fluxratehq/fluxrate-golang-sdk/security) of this repository and
choose **Report a vulnerability**. Only you and the maintainers can see the report. If the button
is missing, open an issue that says only that you need a private channel, and we will open one.

It helps to include the SDK version, your Go version, what an attacker could do, and the
smallest code that shows it. Leave out real API keys and customer data.

## Supported versions

Fixes go into the newest release. v0.1.x are retracted and get none.

The SDK has no third-party dependencies: its HTTP and TLS come from Go's standard library, so
those fixes reach you by updating Go, not the SDK.
