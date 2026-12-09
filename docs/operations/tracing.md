# Tracing

Kynomesh agents can export OpenTelemetry traces. Two parts produce spans: the
**broker** sidecar and the **agent** container. Tracing is off by default in
both.

A trace for one A2A call looks like this:

```text
caller span  ->  broker.jsonrpc  ->  agent span (A2A SDK)
```

The broker reads W3C `traceparent` from the caller and makes its span the parent
of the request it forwards to the agent. An agent that traces with an
OpenTelemetry SDK continues the same trace. Point the broker and the agent at
the same collector to see one connected trace. With broker tracing off,
`traceparent` still reaches the agent unchanged.

## Enable

Set the OTLP endpoint in the env of both containers. Set it once in the
`.spec.templates.agent` templates, `brokerContainer` for the broker and
`agentContainer` for the agent. An agent's own `container.env` wins on a name
collision.

```yaml
apiVersion: kynomesh.kyno.sh/v1alpha1
kind: AgentSet
metadata:
  name: my-agentset
spec:
  pattern: Supervisor
  entry: my-agent
  templates:
    agent:
      brokerContainer:
        env:
          - name: OTEL_EXPORTER_OTLP_ENDPOINT
            value: http://otel-collector.observability:4318
          - name: OTEL_TRACES_SAMPLER
            value: parentbased_traceidratio
          - name: OTEL_TRACES_SAMPLER_ARG
            value: "0.1"
      agentContainer:
        env:
          - name: OTEL_EXPORTER_OTLP_ENDPOINT
            value: http://otel-collector.observability:4318
  agents:
    - name: my-agent
      container:
        image: my-agent:latest
```

Both sides read the standard OpenTelemetry environment variables. These are the
ones that matter here:

| Variable                                                            | Purpose                                                                                             |
| ------------------------------------------------------------------- | --------------------------------------------------------------------------------------------------- |
| `OTEL_EXPORTER_OTLP_ENDPOINT`, `OTEL_EXPORTER_OTLP_TRACES_ENDPOINT` | Collector address. The broker traces when either is set.                                            |
| `OTEL_EXPORTER_OTLP_PROTOCOL`, `OTEL_EXPORTER_OTLP_TRACES_PROTOCOL` | `http/protobuf` (default, port 4318), `http/json`, or `grpc` (port 4317). The traces variable wins. |
| `OTEL_EXPORTER_OTLP_HEADERS`                                        | Headers sent with each export, such as an auth token.                                               |
| `OTEL_TRACES_SAMPLER`, `OTEL_TRACES_SAMPLER_ARG`                    | Sampling. The default follows the caller's decision and samples new traces.                         |
| `OTEL_SERVICE_NAME`                                                 | Service name. The controller sets a default, see below. Set it in `env` to change it.               |
| `OTEL_RESOURCE_ATTRIBUTES`                                          | Extra resource attributes.                                                                          |

The controller sets `OTEL_SERVICE_NAME` on the agent and broker containers of
each agent unless you set it, or set `service.name` in
`OTEL_RESOURCE_ATTRIBUTES`. For the AgentSet `hello` with agents `a1` and `a2`:

| Container | `a1`              | `a2`              |
| --------- | ----------------- | ----------------- |
| agent     | `hello-a1`        | `hello-a2`        |
| broker    | `hello-a1-broker` | `hello-a2-broker` |

> [!NOTE] Give the endpoint as a full URL. `http://` is sent in plaintext and
> `https://` uses TLS. With `http/protobuf`, the exporter appends `/v1/traces`
> to `OTEL_EXPORTER_OTLP_ENDPOINT` and uses `OTEL_EXPORTER_OTLP_TRACES_ENDPOINT`
> as given.

> [!WARNING] On a busy agent the default sampler records every new trace. Set a
> ratio sampler as above to limit volume. Set the same sampler on the agent, or
> its spans follow the broker's sampling decision when `traceparent` carries
> one.

## Broker

The broker starts one server span per proxied request, named
`broker.<transport>`, where transport is `jsonrpc`, `rest`, `grpc`, or
`passthrough`. A stream is one span for its whole lifetime.

| Attribute                   | Description                                                      |
| --------------------------- | ---------------------------------------------------------------- |
| `kynomesh.transport`        | Transport that handled the request.                              |
| `http.request.method`       | HTTP transports only.                                            |
| `url.path`                  | HTTP transports only.                                            |
| `http.response.status_code` | HTTP transports only. A 5xx sets the span status to error.       |
| `rpc.system`, `rpc.method`  | gRPC only.                                                       |
| `rpc.grpc.status_code`      | gRPC only. Server-side codes such as `Unavailable` set an error. |
| `kynomesh.rejected`         | `true` when the max in-flight cap rejected the request.          |
| `kynomesh.stream.messages`  | Stream message count. Set only on streams that carried messages. |

Each span carries the resource attributes `service.name`, `k8s.namespace.name`,
`kynomesh.agentset.name`, and `kynomesh.agentdeploy.name`.

The broker exports spans in the background. If the collector is down, requests
are not affected.

- The broker queues up to 2048 spans and retries. When the queue is full it
  drops new spans. Exports resume on their own once the collector is back.
- Export errors appear in the broker log as `OpenTelemetry error`, after the
  exporter gives up on a batch.
- On shutdown the broker waits up to 2 seconds to flush queued spans, then logs
  `Failed to flush traces`.
- An unsupported protocol value is logged at start-up and the broker runs
  without tracing.

## Agent

The agent container exports its own spans, so it needs its own setup. The broker
does not do this for the agent.

### Python

The A2A Python SDK ships an OpenTelemetry plugin, `a2a.plugins.otel`. It creates
spans for A2A server and client calls. On the server side it reads `traceparent`
from the incoming HTTP headers or gRPC metadata, so its spans become children of
the broker span. On outgoing client calls it injects `traceparent`, so a call to
another agent continues the trace.

The plugin only creates spans. The application configures the OpenTelemetry SDK
and the exporter. Install the extras and the OTLP exporter:

```bash
pip install "a2a-sdk[telemetry]" opentelemetry-sdk opentelemetry-exporter-otlp-proto-http
```

Then set up the provider and register the plugin once at startup, before the
server starts and before the first client call. The
[Kynomesh Python SDK](https://github.com/kynoproj/kynomesh-py) picks up the
global plugin for both its server and `peer_client()`:

```python
from a2a import plugins
from a2a.plugins.otel import OpenTelemetryPlugin
from opentelemetry import trace
from opentelemetry.exporter.otlp.proto.http.trace_exporter import OTLPSpanExporter
from opentelemetry.sdk.trace import TracerProvider
from opentelemetry.sdk.trace.export import BatchSpanProcessor

# The exporter and provider read the OTEL_* env vars set on the container.
provider = TracerProvider()
provider.add_span_processor(BatchSpanProcessor(OTLPSpanExporter()))
trace.set_tracer_provider(provider)

plugins.set_global(plugins.sequential(OpenTelemetryPlugin()))
```

Set `A2A_OTEL_PLUGIN_ENABLED=false` to turn the plugin into a no-op without
removing it.

> [!NOTE] The plugin is marked experimental in a2a-sdk 1.4. The older
> `OTEL_INSTRUMENTATION_A2A_SDK_ENABLED` decorators are deprecated. Creating the
> plugin switches them off, so spans are not duplicated.

### Go and other languages

a2a-go has no OpenTelemetry support as of v2.9.0. The broker span is then the
only server-side span for a call to a Go agent. To see what happens inside the
agent, add the OpenTelemetry SDK for your language, extract `traceparent` from
the incoming request, and start spans from that context.
