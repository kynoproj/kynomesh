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

package telemetry

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/grpc"
)

func clearEnv(t *testing.T) {
	t.Helper()
	for _, k := range []string{
		envEndpoint, envTracesEndpoint, envProtocol, envTracesProtocol, "NAMESPACE",
		"KYNOMESH_AGENTSET_NAME", "KYNOMESH_AGENTDEPLOY_NAME",
	} {
		t.Setenv(k, "")
	}
}

func restoreGlobals(t *testing.T) {
	t.Helper()
	tp, prop := otel.GetTracerProvider(), otel.GetTextMapPropagator()
	t.Cleanup(func() {
		otel.SetTracerProvider(tp)
		otel.SetTextMapPropagator(prop)
	})
}

func TestEnabled(t *testing.T) {
	tests := []struct {
		name string
		env  map[string]string
		want bool
	}{
		{name: "unset", want: false},
		{name: "endpoint", env: map[string]string{envEndpoint: "http://collector:4317"}, want: true},
		{name: "traces endpoint", env: map[string]string{envTracesEndpoint: "http://collector:4317"}, want: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			clearEnv(t)
			for k, v := range tt.env {
				t.Setenv(k, v)
			}
			assert.Equal(t, tt.want, Enabled())
		})
	}
}

func TestSetup_DisabledKeepsNoopProvider(t *testing.T) {
	clearEnv(t)
	restoreGlobals(t)
	before := otel.GetTracerProvider()

	shutdown, err := Setup(context.Background(), "kynomesh-broker")
	require.NoError(t, err)
	require.NotNil(t, shutdown)

	assert.Same(t, before, otel.GetTracerProvider(), "provider must not change when tracing is off")
	assert.NoError(t, shutdown(context.Background()))
}

func TestSetup_DisabledStillSetsW3CPropagator(t *testing.T) {
	clearEnv(t)
	restoreGlobals(t)

	_, err := Setup(context.Background(), "kynomesh-broker")
	require.NoError(t, err)

	assert.Contains(t, otel.GetTextMapPropagator().Fields(), "traceparent")
}

func TestSetup_EnabledInstallsSDKProvider(t *testing.T) {
	clearEnv(t)
	restoreGlobals(t)
	t.Setenv(envEndpoint, "http://127.0.0.1:4317")

	shutdown, err := Setup(context.Background(), "kynomesh-broker")
	require.NoError(t, err)

	_, ok := otel.GetTracerProvider().(*sdktrace.TracerProvider)
	assert.True(t, ok, "want *sdktrace.TracerProvider, got %T", otel.GetTracerProvider())

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	assert.NoError(t, shutdown(ctx))
}

func TestSetup_PropagatorExtractsTraceparent(t *testing.T) {
	clearEnv(t)
	restoreGlobals(t)
	_, err := Setup(context.Background(), "kynomesh-broker")
	require.NoError(t, err)

	const tp = "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"
	ctx := otel.GetTextMapPropagator().Extract(context.Background(),
		propagation.MapCarrier{"traceparent": tp})

	sc := trace.SpanContextFromContext(ctx)
	assert.True(t, sc.IsValid())
	assert.Equal(t, "4bf92f3577b34da6a3ce929d0e0e4736", sc.TraceID().String())
	assert.True(t, sc.IsRemote())
}

func TestNewResource(t *testing.T) {
	clearEnv(t)
	t.Setenv("NAMESPACE", "team-a")
	t.Setenv("KYNOMESH_AGENTSET_NAME", "support")
	t.Setenv("KYNOMESH_AGENTDEPLOY_NAME", "support-v2")

	res, err := newResource(context.Background(), "kynomesh-broker")
	require.NoError(t, err)

	got := map[string]string{}
	for _, kv := range res.Attributes() {
		got[string(kv.Key)] = kv.Value.AsString()
	}
	assert.Equal(t, "kynomesh-broker", got["service.name"])
	assert.Equal(t, "team-a", got["k8s.namespace.name"])
	assert.Equal(t, "support", got["kynomesh.agentset.name"])
	assert.Equal(t, "support-v2", got["kynomesh.agentdeploy.name"])
}

func TestNewResource_OmitsUnsetLabels(t *testing.T) {
	clearEnv(t)

	res, err := newResource(context.Background(), "kynomesh-broker")
	require.NoError(t, err)

	for _, kv := range res.Attributes() {
		assert.NotContains(t, string(kv.Key), "kynomesh.agent")
		assert.NotEqual(t, "k8s.namespace.name", string(kv.Key))
	}
}

func TestProtocol(t *testing.T) {
	tests := []struct {
		name string
		env  map[string]string
		want string
	}{
		{name: "unset defaults to http/protobuf", want: protocolHTTPProtobuf},
		{name: "general", env: map[string]string{envProtocol: "grpc"}, want: protocolGRPC},
		{name: "traces overrides general", env: map[string]string{envProtocol: "grpc", envTracesProtocol: "http/protobuf"}, want: protocolHTTPProtobuf},
		{name: "traces only", env: map[string]string{envTracesProtocol: "grpc"}, want: protocolGRPC},
		{name: "http/json", env: map[string]string{envProtocol: "http/json"}, want: protocolHTTPJSON},
		{name: "surrounding space is trimmed", env: map[string]string{envProtocol: " grpc "}, want: protocolGRPC},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			clearEnv(t)
			for k, v := range tt.env {
				t.Setenv(k, v)
			}
			assert.Equal(t, tt.want, protocol())
		})
	}
}

func TestNewExporter_RejectsUnknownProtocol(t *testing.T) {
	for _, p := range []string{"thrift", "GRPC", "http"} {
		t.Run(p, func(t *testing.T) {
			clearEnv(t)
			t.Setenv(envProtocol, p)

			exp, err := newExporter(context.Background())

			require.Error(t, err)
			assert.Nil(t, exp)
			assert.Contains(t, err.Error(), p)
			assert.Contains(t, err.Error(), protocolGRPC)
			assert.Contains(t, err.Error(), protocolHTTPProtobuf)
			assert.Contains(t, err.Error(), protocolHTTPJSON)
		})
	}
}

func TestSetup_UnknownProtocolFails(t *testing.T) {
	clearEnv(t)
	restoreGlobals(t)
	t.Setenv(envEndpoint, "http://127.0.0.1:4318")
	t.Setenv(envProtocol, "thrift")
	before := otel.GetTracerProvider()

	shutdown, err := Setup(context.Background(), "kynomesh-broker")

	require.Error(t, err)
	assert.Nil(t, shutdown)
	assert.Same(t, before, otel.GetTracerProvider(), "provider must not change on failure")
}

func emitOneSpan(t *testing.T, shutdown func(context.Context) error) {
	t.Helper()
	_, span := otel.Tracer("test").Start(context.Background(), "probe")
	span.End()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.NoError(t, shutdown(ctx))
}

func TestSetup_DefaultExportsOverHTTPProtobuf(t *testing.T) {
	clearEnv(t)
	restoreGlobals(t)
	type seen struct{ method, path, contentType string }
	got := make(chan seen, 4)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		got <- seen{r.Method, r.URL.Path, r.Header.Get("Content-Type")}
	}))
	t.Cleanup(srv.Close)
	t.Setenv(envEndpoint, srv.URL)

	shutdown, err := Setup(context.Background(), "kynomesh-broker")
	require.NoError(t, err)
	emitOneSpan(t, shutdown)

	select {
	case s := <-got:
		assert.Equal(t, http.MethodPost, s.method)
		assert.Equal(t, "/v1/traces", s.path)
		assert.Equal(t, "application/x-protobuf", s.contentType)
	case <-time.After(2 * time.Second):
		t.Fatal("collector never received an export")
	}
}

func TestSetup_HTTPJSONProtocolExportsJSON(t *testing.T) {
	clearEnv(t)
	restoreGlobals(t)
	type seen struct{ path, contentType, body string }
	got := make(chan seen, 4)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got <- seen{r.URL.Path, r.Header.Get("Content-Type"), string(b)}
	}))
	t.Cleanup(srv.Close)
	t.Setenv(envEndpoint, srv.URL)
	t.Setenv(envProtocol, protocolHTTPJSON)

	shutdown, err := Setup(context.Background(), "kynomesh-broker")
	require.NoError(t, err)
	emitOneSpan(t, shutdown)

	select {
	case s := <-got:
		assert.Equal(t, "/v1/traces", s.path)
		assert.Equal(t, "application/json", s.contentType)
		assert.Contains(t, s.body, `"resourceSpans"`)
		assert.Contains(t, s.body, `"probe"`)
	case <-time.After(2 * time.Second):
		t.Fatal("collector never received an export")
	}
}

func TestSetup_GRPCProtocolExportsOverGRPC(t *testing.T) {
	clearEnv(t)
	restoreGlobals(t)
	methods := make(chan string, 4)
	srv := grpc.NewServer(grpc.UnknownServiceHandler(func(_ any, ss grpc.ServerStream) error {
		method, _ := grpc.MethodFromServerStream(ss)
		methods <- method
		return nil
	}))
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(srv.Stop)
	t.Setenv(envEndpoint, "http://"+ln.Addr().String())
	t.Setenv(envProtocol, protocolGRPC)

	shutdown, err := Setup(context.Background(), "kynomesh-broker")
	require.NoError(t, err)
	emitOneSpan(t, shutdown)

	select {
	case m := <-methods:
		assert.Equal(t, "/opentelemetry.proto.collector.trace.v1.TraceService/Export", m)
	case <-time.After(2 * time.Second):
		t.Fatal("collector never received an export")
	}
}
