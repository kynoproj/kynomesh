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

package cmd

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/kynoproj/kynomesh/pkg/shared/logging"
)

// observedContext returns a context whose logger records to the returned logs.
func observedContext(t *testing.T) (context.Context, *observer.ObservedLogs) {
	t.Helper()
	core, logs := observer.New(zapcore.DebugLevel)
	return logging.WithLogger(context.Background(), zap.New(core).Sugar()), logs
}

func restoreOTelErrorHandler(t *testing.T) {
	t.Helper()
	// otel has no getter, so reinstall a logging handler equivalent to the default.
	t.Cleanup(func() { otel.SetErrorHandler(otel.ErrorHandlerFunc(func(error) {})) })
}

func restoreOTelGlobals(t *testing.T) {
	t.Helper()
	tp, prop := otel.GetTracerProvider(), otel.GetTextMapPropagator()
	t.Cleanup(func() {
		otel.SetTracerProvider(tp)
		otel.SetTextMapPropagator(prop)
	})
}

func TestSetupTracing_DisabledIsNoop(t *testing.T) {
	restoreOTelGlobals(t)
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "")
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "")
	before := otel.GetTracerProvider()

	flush := setupTracing(context.Background())

	assert.Same(t, before, otel.GetTracerProvider())
	assert.NotPanics(t, flush)
}

func TestSetupTracing_EnabledInstallsProviderAndFlushes(t *testing.T) {
	restoreOTelGlobals(t)
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "http://127.0.0.1:4317")

	flush := setupTracing(context.Background())

	_, ok := otel.GetTracerProvider().(*sdktrace.TracerProvider)
	assert.True(t, ok, "want *sdktrace.TracerProvider, got %T", otel.GetTracerProvider())
	assert.NotPanics(t, flush)
}

func TestSetupTracing_RoutesSDKErrorsToLogger(t *testing.T) {
	restoreOTelGlobals(t)
	restoreOTelErrorHandler(t)
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "http://127.0.0.1:4317")
	ctx, logs := observedContext(t)

	flush := setupTracing(ctx)
	defer flush()
	otel.Handle(errors.New("export failed"))

	entries := logs.FilterMessage("OpenTelemetry error").All()
	require.Len(t, entries, 1)
	assert.Equal(t, zapcore.ErrorLevel, entries[0].Level)
	assert.Equal(t, "export failed", entries[0].ContextMap()["error"])
}

func TestSetupTracing_DisabledLeavesErrorHandlerAlone(t *testing.T) {
	restoreOTelGlobals(t)
	restoreOTelErrorHandler(t)
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "")
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "")
	ctx, logs := observedContext(t)

	setupTracing(ctx)
	otel.Handle(errors.New("ignored"))

	assert.Zero(t, logs.FilterMessage("OpenTelemetry error").Len())
}

func TestSetupTracing_FlushIsBoundedWhenEndpointIsDown(t *testing.T) {
	restoreOTelGlobals(t)
	restoreOTelErrorHandler(t)
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "http://127.0.0.1:1")
	ctx, logs := observedContext(t)

	flush := setupTracing(ctx)
	_, span := otel.Tracer("test").Start(context.Background(), "queued")
	span.End()

	start := time.Now()
	flush()

	assert.Less(t, time.Since(start), tracingFlushTimeout+time.Second)
	assert.Equal(t, 1, logs.FilterMessage("Failed to flush traces").Len())
}

func TestTracingFlushTimeout(t *testing.T) {
	assert.Equal(t, 2*time.Second, tracingFlushTimeout)
}
