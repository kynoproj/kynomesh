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
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	oteltrace "go.opentelemetry.io/otel/trace"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/metadata"

	"github.com/kynoproj/kynomesh/pkg/broker/ratelimit"
)

const (
	testTraceID     = "4bf92f3577b34da6a3ce929d0e0e4736"
	testParentSpan  = "00f067aa0ba902b7"
	testTraceparent = "00-" + testTraceID + "-" + testParentSpan + "-01"
)

// installSpanRecorder swaps in an in-memory tracer provider and the W3C
// propagator for the test, then restores the previous globals.
func installSpanRecorder(t *testing.T) *tracetest.SpanRecorder {
	t.Helper()
	rec := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec))
	prevTP, prevProp := otel.GetTracerProvider(), otel.GetTextMapPropagator()
	otel.SetTracerProvider(tp)
	otel.SetTextMapPropagator(propagation.TraceContext{})
	t.Cleanup(func() {
		_ = tp.Shutdown(context.Background())
		otel.SetTracerProvider(prevTP)
		otel.SetTextMapPropagator(prevProp)
	})
	return rec
}

func spanAttrs(s sdktrace.ReadOnlySpan) map[string]attribute.Value {
	m := map[string]attribute.Value{}
	for _, kv := range s.Attributes() {
		m[string(kv.Key)] = kv.Value
	}
	return m
}

// onlySpan returns the single ended span, failing if there is not exactly one.
func onlySpan(t *testing.T, rec *tracetest.SpanRecorder) sdktrace.ReadOnlySpan {
	t.Helper()
	spans := rec.Ended()
	require.Len(t, spans, 1)
	return spans[0]
}

func traceparentOf(t *testing.T, h string) oteltrace.SpanContext {
	t.Helper()
	ctx := propagation.TraceContext{}.Extract(context.Background(),
		propagation.MapCarrier{"traceparent": h})
	sc := oteltrace.SpanContextFromContext(ctx)
	require.True(t, sc.IsValid(), "invalid traceparent %q", h)
	return sc
}

func TestWrapHTTP_Trace_StartsServerSpan(t *testing.T) {
	rec := installSpanRecorder(t)
	set := NewMetrics(prometheus.NewRegistry()).JSONRPCSet()

	wrapped := wrapHTTP(nil, set, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	wrapped.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("POST", "/a2a/jsonrpc", nil))

	span := onlySpan(t, rec)
	assert.Equal(t, "broker.jsonrpc", span.Name())
	assert.Equal(t, oteltrace.SpanKindServer, span.SpanKind())
	attrs := spanAttrs(span)
	assert.Equal(t, TransportJSONRPC, attrs["kynomesh.transport"].AsString())
	assert.Equal(t, "POST", attrs["http.request.method"].AsString())
	assert.Equal(t, "/a2a/jsonrpc", attrs["url.path"].AsString())
	assert.EqualValues(t, 200, attrs["http.response.status_code"].AsInt64())
	assert.Equal(t, codes.Unset, span.Status().Code)
}

func TestWrapHTTP_Trace_ContinuesIncomingTrace(t *testing.T) {
	rec := installSpanRecorder(t)
	set := NewMetrics(prometheus.NewRegistry()).RESTSet()

	wrapped := wrapHTTP(nil, set, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	req := httptest.NewRequest("GET", "/a2a/rest/x", nil)
	req.Header.Set("traceparent", testTraceparent)
	wrapped.ServeHTTP(httptest.NewRecorder(), req)

	span := onlySpan(t, rec)
	assert.Equal(t, testTraceID, span.SpanContext().TraceID().String())
	assert.Equal(t, testParentSpan, span.Parent().SpanID().String())
	assert.True(t, span.Parent().IsRemote())
}

func TestWrapHTTP_Trace_InjectsSpanIntoForwardedRequest(t *testing.T) {
	rec := installSpanRecorder(t)
	set := NewMetrics(prometheus.NewRegistry()).JSONRPCSet()

	var forwarded string
	wrapped := wrapHTTP(nil, set, http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		forwarded = r.Header.Get("traceparent")
	}))
	req := httptest.NewRequest("POST", "/a2a/jsonrpc", nil)
	req.Header.Set("traceparent", testTraceparent)
	wrapped.ServeHTTP(httptest.NewRecorder(), req)

	span := onlySpan(t, rec)
	got := traceparentOf(t, forwarded)
	assert.Equal(t, testTraceID, got.TraceID().String())
	assert.Equal(t, span.SpanContext().SpanID(), got.SpanID(),
		"the agent must see the broker span as its parent")
	assert.Equal(t, testTraceparent, req.Header.Get("traceparent"),
		"the caller's request must not be mutated")
}

func TestWrapHTTP_Trace_StartsRootTraceWithoutIncomingContext(t *testing.T) {
	rec := installSpanRecorder(t)
	set := NewMetrics(prometheus.NewRegistry()).JSONRPCSet()

	var forwarded string
	wrapped := wrapHTTP(nil, set, http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		forwarded = r.Header.Get("traceparent")
	}))
	wrapped.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("POST", "/", nil))

	span := onlySpan(t, rec)
	assert.False(t, span.Parent().IsValid())
	assert.Equal(t, span.SpanContext().TraceID(), traceparentOf(t, forwarded).TraceID())
}

func TestWrapHTTP_Trace_MarksRejection(t *testing.T) {
	rec := installSpanRecorder(t)
	set := NewMetrics(prometheus.NewRegistry()).JSONRPCSet()
	limiter := ratelimit.NewLimiter(1)
	_, ok := limiter.Acquire() // hold the only slot
	require.True(t, ok)

	called := false
	wrapped := wrapHTTP(limiter, set, http.HandlerFunc(func(http.ResponseWriter, *http.Request) { called = true }))
	w := httptest.NewRecorder()
	wrapped.ServeHTTP(w, httptest.NewRequest("POST", "/a2a/jsonrpc", nil))

	require.Equal(t, http.StatusTooManyRequests, w.Code)
	require.False(t, called)
	span := onlySpan(t, rec)
	attrs := spanAttrs(span)
	assert.True(t, attrs["kynomesh.rejected"].AsBool())
	assert.EqualValues(t, 429, attrs["http.response.status_code"].AsInt64())
	assert.Equal(t, codes.Unset, span.Status().Code, "a 4xx is not a server error")
}

func TestWrapHTTP_Trace_MarksServerErrors(t *testing.T) {
	rec := installSpanRecorder(t)
	set := NewMetrics(prometheus.NewRegistry()).JSONRPCSet()

	wrapped := wrapHTTP(nil, set, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
	}))
	wrapped.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("POST", "/", nil))

	span := onlySpan(t, rec)
	assert.Equal(t, codes.Error, span.Status().Code)
	assert.EqualValues(t, 502, spanAttrs(span)["http.response.status_code"].AsInt64())
}

func TestWrapHTTP_Trace_CountsStreamMessages(t *testing.T) {
	rec := installSpanRecorder(t)
	set := NewMetrics(prometheus.NewRegistry()).RESTSet()

	wrapped := wrapHTTP(nil, set, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(strings.Repeat("data: x\n\n", 3)))
	}))
	wrapped.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("POST", "/a2a/rest/message:stream", nil))

	assert.EqualValues(t, 3, spanAttrs(onlySpan(t, rec))["kynomesh.stream.messages"].AsInt64())
}

func TestWrapHTTP_Trace_NonStreamHasNoMessageCount(t *testing.T) {
	rec := installSpanRecorder(t)
	set := NewMetrics(prometheus.NewRegistry()).RESTSet()

	wrapped := wrapHTTP(nil, set, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("ok"))
	}))
	wrapped.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/", nil))

	assert.NotContains(t, spanAttrs(onlySpan(t, rec)), "kynomesh.stream.messages")
}

func TestWrapHTTP_Trace_PassesTraceparentThroughWithoutProvider(t *testing.T) {
	// No provider installed: the global default is a no-op.
	prevProp := otel.GetTextMapPropagator()
	otel.SetTextMapPropagator(propagation.TraceContext{})
	t.Cleanup(func() { otel.SetTextMapPropagator(prevProp) })
	set := NewMetrics(prometheus.NewRegistry()).JSONRPCSet()

	var forwarded string
	wrapped := wrapHTTP(nil, set, http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		forwarded = r.Header.Get("traceparent")
	}))
	req := httptest.NewRequest("POST", "/", nil)
	req.Header.Set("traceparent", testTraceparent)
	wrapped.ServeHTTP(httptest.NewRecorder(), req)

	got := traceparentOf(t, forwarded)
	assert.Equal(t, testTraceID, got.TraceID().String())
	assert.Equal(t, testParentSpan, got.SpanID().String(),
		"with tracing off the caller's context must reach the agent unchanged")
}

// startGRPCTracePair is startGRPCPairWithLimiter with a backend that records
// the incoming metadata of every call.
func startGRPCTracePair(t *testing.T, limiter ratelimit.Limiter) (brokerAddr string, backendMD <-chan metadata.MD) {
	t.Helper()
	mdCh := make(chan metadata.MD, 8)

	socketPath := filepath.Join(shortSocketDir(t), "g.sock")
	backendLn, err := net.Listen("unix", socketPath)
	require.NoError(t, err)
	backendSrv := grpc.NewServer(grpc.UnaryInterceptor(
		func(ctx context.Context, req any, _ *grpc.UnaryServerInfo, h grpc.UnaryHandler) (any, error) {
			md, _ := metadata.FromIncomingContext(ctx)
			mdCh <- md
			return h(ctx, req)
		}))
	hsvc := health.NewServer()
	hsvc.SetServingStatus("", healthpb.HealthCheckResponse_SERVING)
	healthpb.RegisterHealthServer(backendSrv, hsvc)
	go func() { _ = backendSrv.Serve(backendLn) }()
	t.Cleanup(backendSrv.Stop)

	backendConn, err := grpc.NewClient("unix://"+socketPath, grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	t.Cleanup(func() { _ = backendConn.Close() })

	brokerLn, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	brokerSrv := grpc.NewServer(GRPCPassthroughOptions(backendConn, NewMetrics(prometheus.NewRegistry()), limiter)...)
	go func() { _ = brokerSrv.Serve(brokerLn) }()
	t.Cleanup(brokerSrv.Stop)
	return brokerLn.Addr().String(), mdCh
}

func dialGRPC(t *testing.T, addr string) *grpc.ClientConn {
	t.Helper()
	conn, err := grpc.NewClient(addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

func TestGRPCPassthrough_Trace_SpanAndPropagation(t *testing.T) {
	rec := installSpanRecorder(t)
	addr, backendMD := startGRPCTracePair(t, nil)
	conn := dialGRPC(t, addr)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ctx = metadata.AppendToOutgoingContext(ctx, "traceparent", testTraceparent)
	_, err := healthpb.NewHealthClient(conn).Check(ctx, &healthpb.HealthCheckRequest{})
	require.NoError(t, err)

	var md metadata.MD
	select {
	case md = <-backendMD:
	case <-time.After(2 * time.Second):
		t.Fatal("backend never saw the call")
	}
	require.Eventually(t, func() bool { return len(rec.Ended()) == 1 }, 2*time.Second, 10*time.Millisecond)
	span := rec.Ended()[0]

	assert.Equal(t, "broker.grpc", span.Name())
	assert.Equal(t, oteltrace.SpanKindServer, span.SpanKind())
	assert.Equal(t, testTraceID, span.SpanContext().TraceID().String())
	assert.Equal(t, testParentSpan, span.Parent().SpanID().String())
	attrs := spanAttrs(span)
	assert.Equal(t, TransportGRPC, attrs["kynomesh.transport"].AsString())
	assert.Equal(t, "/grpc.health.v1.Health/Check", attrs["rpc.method"].AsString())
	assert.EqualValues(t, 0, attrs["rpc.grpc.status_code"].AsInt64())

	require.Len(t, md.Get("traceparent"), 1)
	got := traceparentOf(t, md.Get("traceparent")[0])
	assert.Equal(t, span.SpanContext().SpanID(), got.SpanID(),
		"the agent must see the broker span as its parent")
}

func TestGRPCPassthrough_Trace_MarksRejection(t *testing.T) {
	rec := installSpanRecorder(t)
	limiter := ratelimit.NewLimiter(1)
	_, ok := limiter.Acquire() // hold the only slot
	require.True(t, ok)
	addr, _ := startGRPCTracePair(t, limiter)
	conn := dialGRPC(t, addr)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err := healthpb.NewHealthClient(conn).Check(ctx, &healthpb.HealthCheckRequest{})
	require.Error(t, err)

	require.Eventually(t, func() bool { return len(rec.Ended()) == 1 }, 2*time.Second, 10*time.Millisecond)
	attrs := spanAttrs(rec.Ended()[0])
	assert.True(t, attrs["kynomesh.rejected"].AsBool())
	assert.EqualValues(t, 8 /*ResourceExhausted*/, attrs["rpc.grpc.status_code"].AsInt64())
}
