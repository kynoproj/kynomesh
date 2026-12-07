# Tracing

The broker sidecar can export OpenTelemetry traces. It is off by default. The
controller and daemon do not emit traces. Metrics stay on Prometheus, see
[Metrics](metrics.md).

## Enable

Set an OTLP endpoint in the broker container's env. Use the AgentSet
`brokerContainer` template:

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
  agents:
    - name: my-agent
      container:
        image: my-agent:latest
```

The broker reads the standard OpenTelemetry environment variables. These are
the ones that matter here:

| Variable                                                          | Purpose                                                                    |
| ----------------------------------------------------------------- | -------------------------------------------------------------------------- |
| `OTEL_EXPORTER_OTLP_ENDPOINT`, `OTEL_EXPORTER_OTLP_TRACES_ENDPOINT` | Collector address. Tracing is on when either is set.                       |
| `OTEL_EXPORTER_OTLP_PROTOCOL`, `OTEL_EXPORTER_OTLP_TRACES_PROTOCOL` | `http/protobuf` (default, port 4318), `http/json`, or `grpc` (port 4317). The traces variable wins. |
| `OTEL_EXPORTER_OTLP_HEADERS`                                      | Headers sent with each export, such as an auth token.                      |
| `OTEL_TRACES_SAMPLER`, `OTEL_TRACES_SAMPLER_ARG`                  | Sampling. The default follows the caller's decision and samples new traces. |
| `OTEL_SERVICE_NAME`                                               | Overrides the service name, `kynomesh-broker` by default.                  |
| `OTEL_RESOURCE_ATTRIBUTES`                                        | Extra resource attributes.                                                 |

> [!NOTE]
> Any other protocol value is an error. The broker logs it
> and runs without tracing. Give the endpoint as a full URL: `http://` is sent
> in plaintext and `https://` uses TLS. With `http/protobuf`, the exporter
> appends `/v1/traces` to `OTEL_EXPORTER_OTLP_ENDPOINT`, but uses
> `OTEL_EXPORTER_OTLP_TRACES_ENDPOINT` as given.

> [!WARNING]
> On a busy agent the default sampler records every new trace. Set a ratio
> sampler as above to limit volume.

## Spans

The broker starts one server span per proxied request, named
`broker.<transport>` where transport is `jsonrpc`, `rest`, `grpc`, or
`passthrough`. A stream is one span for its whole lifetime.

| Attribute                   | Description                                                       |
| --------------------------- | ----------------------------------------------------------------- |
| `kynomesh.transport`        | Transport that handled the request.                               |
| `http.request.method`       | HTTP transports only.                                             |
| `url.path`                  | HTTP transports only.                                             |
| `http.response.status_code` | HTTP transports only. A 5xx sets the span status to error.        |
| `rpc.system`, `rpc.method`  | gRPC only.                                                        |
| `rpc.grpc.status_code`      | gRPC only. Server-side codes such as `Unavailable` set an error.  |
| `kynomesh.rejected`         | `true` when the max in-flight cap rejected the request.           |
| `kynomesh.stream.messages`  | Stream message count. Set only on streams that carried messages.  |

Each span carries the resource attributes `service.name`, `k8s.namespace.name`,
`kynomesh.agentset.name`, and `kynomesh.agentdeploy.name`.

## Propagation

The broker reads W3C `traceparent` from the caller and makes its span the
parent of the request it forwards to the agent. An agent that uses an
OpenTelemetry SDK, such as the A2A Python SDK's OpenTelemetry plugin, continues
the same trace. With tracing off, `traceparent` still reaches the agent
unchanged.

## When the collector is down

An unreachable collector does not affect proxied requests. The broker queues up
to 2048 spans and retries in the background. When the queue is full it drops new
spans, and exports resume on their own once the collector is back. Export
errors appear in the broker log as `OpenTelemetry error`, after the exporter
gives up on a batch. On shutdown the broker waits up to 2 seconds to flush
queued spans, then logs `Failed to flush traces`.
