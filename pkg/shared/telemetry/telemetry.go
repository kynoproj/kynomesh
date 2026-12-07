/*
Copyright 2026 The Kynoproj Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

// Package telemetry wires OpenTelemetry tracing for Kynomesh binaries.
// It is a leaf package and must not import pkg/apis/....
package telemetry

import (
	"context"
	"fmt"
	"os"
	"strings"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracegrpc"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
)

// Standard OTLP exporter env vars. Tracing is on when either endpoint is set.
const (
	envEndpoint       = "OTEL_EXPORTER_OTLP_ENDPOINT"
	envTracesEndpoint = "OTEL_EXPORTER_OTLP_TRACES_ENDPOINT"
	envProtocol       = "OTEL_EXPORTER_OTLP_PROTOCOL"
	envTracesProtocol = "OTEL_EXPORTER_OTLP_TRACES_PROTOCOL"
)

// OTLP protocol values. Unset means http/protobuf, as in the OTel spec.
const (
	protocolGRPC         = "grpc"
	protocolHTTPProtobuf = "http/protobuf"
	protocolHTTPJSON     = "http/json"
)

// Env vars read for resource attributes. Duplicated from
// pkg/apis/kynomesh/v1alpha1, as in pkg/shared/logging.
const (
	envNamespace       = "NAMESPACE"
	envAgentSetName    = "KYNOMESH_AGENTSET_NAME"
	envAgentDeployName = "KYNOMESH_AGENTDEPLOY_NAME"
)

// Enabled reports whether an OTLP endpoint is configured.
func Enabled() bool {
	return os.Getenv(envEndpoint) != "" || os.Getenv(envTracesEndpoint) != ""
}

// Setup installs the W3C trace context propagator and, when Enabled, an OTLP
// TracerProvider. The exporter speaks grpc or http/protobuf, see protocol(). Sampling and exporter settings come from the standard
// OTEL_* env vars. The returned func flushes and stops the provider. It is a
// no-op when tracing is off.
func Setup(ctx context.Context, serviceName string) (func(context.Context) error, error) {
	otel.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator(
		propagation.TraceContext{}, propagation.Baggage{}))

	if !Enabled() {
		return func(context.Context) error { return nil }, nil
	}

	res, err := newResource(ctx, serviceName)
	if err != nil {
		return nil, fmt.Errorf("building otel resource: %w", err)
	}
	exp, err := newExporter(ctx)
	if err != nil {
		return nil, fmt.Errorf("creating otlp trace exporter: %w", err)
	}
	tp := sdktrace.NewTracerProvider(
		sdktrace.WithBatcher(exp),
		sdktrace.WithResource(res),
	)
	otel.SetTracerProvider(tp)
	return tp.Shutdown, nil
}

// protocol returns the OTLP protocol from the environment. The traces-specific
// variable wins over the general one.
func protocol() string {
	for _, env := range []string{envTracesProtocol, envProtocol} {
		if v := strings.TrimSpace(os.Getenv(env)); v != "" {
			return v
		}
	}
	return protocolHTTPProtobuf
}

// newExporter builds the OTLP exporter for protocol(). Endpoint, headers, TLS
// and timeouts come from the standard OTEL_EXPORTER_OTLP_* env vars.
func newExporter(ctx context.Context) (sdktrace.SpanExporter, error) {
	switch p := protocol(); p {
	case protocolGRPC:
		return otlptracegrpc.New(ctx)
	case protocolHTTPProtobuf:
		return otlptracehttp.New(ctx, otlptracehttp.WithEncoding(otlptracehttp.EncodingProtobuf))
	case protocolHTTPJSON:
		return otlptracehttp.New(ctx, otlptracehttp.WithEncoding(otlptracehttp.EncodingJSON))
	default:
		return nil, fmt.Errorf("unsupported OTLP protocol %q, want %q, %q or %q",
			p, protocolGRPC, protocolHTTPProtobuf, protocolHTTPJSON)
	}
}

// newResource describes this process. OTEL_SERVICE_NAME and
// OTEL_RESOURCE_ATTRIBUTES override the defaults.
func newResource(ctx context.Context, serviceName string) (*resource.Resource, error) {
	attrs := []attribute.KeyValue{attribute.String("service.name", serviceName)}
	for _, kv := range []struct{ key, env string }{
		{"k8s.namespace.name", envNamespace},
		{"kynomesh.agentset.name", envAgentSetName},
		{"kynomesh.agentdeploy.name", envAgentDeployName},
	} {
		if v := os.Getenv(kv.env); v != "" {
			attrs = append(attrs, attribute.String(kv.key, v))
		}
	}
	return resource.New(ctx,
		resource.WithAttributes(attrs...),
		resource.WithFromEnv(),
	)
}
