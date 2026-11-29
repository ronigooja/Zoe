# Operations entry points

See the [configuration contract](design/flows/configuration.md) for independent
model consumers, atomic configuration changes, and retained deployment state.

Implementation entry points:

- [Operator configuration](../cmd/zoe/configure.go)
- [Menu and operations](../cmd/zoe/operations.go)
- [Runner](../internal/runner/engine.go)
- [Deployment implementation](../deploy/linux/)

Deploy the gateway with request fencing before enabling the Zoe build that
uses it. After five minutes from creation or from an unknown-outcome quarantine,
an unbound call can clear its matching Zoe pool hold only on definitive gateway
attestation. A missing fence endpoint, an unresolved gateway account reservation,
or an indeterminate response leaves the hold in place.

Implementation locations do not establish conformance. Record any verification under the
[acceptance boundary](development.md#evidence-and-acceptance).

## Model logging

Zoe operational logs must not contain model instructions, conversation text, model
requests or replies, tool payloads, or memory queries and results, at any log
level. Use metadata such as operation, status, duration, and fixed error codes.
The live [Model Monitor](design/flows/model-monitor.md) and its local API are
separate from operational logging.
