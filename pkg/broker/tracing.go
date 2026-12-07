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

package broker

import (
	"context"
	"net/http"
	"sync/atomic"

	"github.com/prometheus/client_golang/prometheus"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	otelcodes "go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
)

const tracerName = "github.com/kynoproj/kynomesh/pkg/broker"

// Span attribute keys. The http.* and rpc.* keys follow OpenTelemetry
// semantic conventions.
const (
	attrTransport      = "kynomesh.transport"
	attrRejected       = "kynomesh.rejected"
	attrStreamMessages = "kynomesh.stream.messages"
)

// tracer is looked up per call so it follows the current global provider.
func tracer() trace.Tracer { return otel.Tracer(tracerName) }

// tallyCounter counts increments alongside the wrapped Prometheus counter, so
// a span can report the stream message count of one request.
type tallyCounter struct {
	prometheus.Counter
	n atomic.Int64
}

func newTallyCounter(c prometheus.Counter) *tallyCounter { return &tallyCounter{Counter: c} }

func (c *tallyCounter) Inc() {
	c.n.Add(1)
	c.Counter.Inc()
}

func (c *tallyCounter) Add(v float64) {
	c.n.Add(int64(v))
	c.Counter.Add(v)
}

// startHTTPSpan extracts the caller's trace context, starts a server span, and
// returns a copy of r that carries the span to the agent in its headers.
func startHTTPSpan(r *http.Request, transport string) (*http.Request, trace.Span) {
	ctx := otel.GetTextMapPropagator().Extract(r.Context(), propagation.HeaderCarrier(r.Header))
	ctx, span := tracer().Start(ctx, "broker."+transport,
		trace.WithSpanKind(trace.SpanKindServer),
		trace.WithAttributes(
			attribute.String(attrTransport, transport),
			attribute.String("http.request.method", r.Method),
			attribute.String("url.path", r.URL.Path),
		))
	out := r.Clone(ctx)
	otel.GetTextMapPropagator().Inject(ctx, propagation.HeaderCarrier(out.Header))
	return out, span
}

// endHTTPSpan records the response and ends the span. messages is the SSE
// event count; it is only recorded when positive.
func endHTTPSpan(span trace.Span, statusCode int, messages int64) {
	span.SetAttributes(attribute.Int("http.response.status_code", statusCode))
	if statusCode >= http.StatusInternalServerError {
		span.SetStatus(otelcodes.Error, http.StatusText(statusCode))
	}
	if messages > 0 {
		span.SetAttributes(attribute.Int64(attrStreamMessages, messages))
	}
	span.End()
}

// metadataCarrier adapts gRPC metadata to a propagation.TextMapCarrier.
type metadataCarrier metadata.MD

func (c metadataCarrier) Get(key string) string {
	if v := metadata.MD(c).Get(key); len(v) > 0 {
		return v[0]
	}
	return ""
}

func (c metadataCarrier) Set(key, value string) { metadata.MD(c).Set(key, value) }

func (c metadataCarrier) Keys() []string {
	keys := make([]string, 0, len(c))
	for k := range c {
		keys = append(keys, k)
	}
	return keys
}

// startGRPCSpan extracts the caller's trace context from the incoming
// metadata and starts a server span.
func startGRPCSpan(ctx context.Context) (context.Context, trace.Span) {
	if md, ok := metadata.FromIncomingContext(ctx); ok {
		ctx = otel.GetTextMapPropagator().Extract(ctx, metadataCarrier(md))
	}
	attrs := []attribute.KeyValue{
		attribute.String(attrTransport, TransportGRPC),
		attribute.String("rpc.system", "grpc"),
	}
	if method, ok := grpc.Method(ctx); ok {
		attrs = append(attrs, attribute.String("rpc.method", method))
	}
	return tracer().Start(ctx, "broker."+TransportGRPC,
		trace.WithSpanKind(trace.SpanKindServer), trace.WithAttributes(attrs...))
}

// endGRPCSpan records the final status code and ends the span.
func endGRPCSpan(span trace.Span, code codes.Code, messages int64) {
	span.SetAttributes(attribute.Int("rpc.grpc.status_code", int(code)))
	if isGRPCServerError(code) {
		span.SetStatus(otelcodes.Error, code.String())
	}
	if messages > 0 {
		span.SetAttributes(attribute.Int64(attrStreamMessages, messages))
	}
	span.End()
}

// isGRPCServerError reports the codes OpenTelemetry treats as server errors.
func isGRPCServerError(code codes.Code) bool {
	switch code {
	case codes.Unknown, codes.DeadlineExceeded, codes.Unimplemented,
		codes.Internal, codes.Unavailable, codes.DataLoss:
		return true
	}
	return false
}

// injectGRPC returns outgoing metadata for the agent: a copy of the caller's
// metadata with the span from ctx as the trace parent.
func injectGRPC(ctx context.Context) metadata.MD {
	md := metadata.MD{}
	if in, ok := metadata.FromIncomingContext(ctx); ok {
		md = in.Copy()
	}
	otel.GetTextMapPropagator().Inject(ctx, metadataCarrier(md))
	return md
}
