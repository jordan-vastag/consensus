// Package telemetry wires up OpenTelemetry logs and metrics for the backend.
//
// Export is configured with the standard OTEL_* environment variables
// (OTEL_EXPORTER_OTLP_ENDPOINT, OTEL_SERVICE_NAME, OTEL_RESOURCE_ATTRIBUTES,
// OTEL_METRIC_EXPORT_INTERVAL, ...). When OTEL_EXPORTER_OTLP_ENDPOINT is unset,
// as in local development, nothing is exported: logs go to stdout only and
// metric instruments are no-ops.
package telemetry

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"

	"go.opentelemetry.io/contrib/bridges/otelslog"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/exporters/otlp/otlplog/otlploghttp"
	"go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetrichttp"
	"go.opentelemetry.io/otel/log/global"
	sdklog "go.opentelemetry.io/otel/sdk/log"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/resource"
	semconv "go.opentelemetry.io/otel/semconv/v1.40.0"
)

// scopeName is the instrumentation scope for all of the backend's own telemetry.
const scopeName = "consensus"

const defaultServiceName = "consensus-backend"

// Shutdown flushes buffered telemetry and releases exporters.
type Shutdown func(context.Context) error

// Setup installs the default slog logger and, when an OTLP endpoint is
// configured, the global OpenTelemetry meter and logger providers.
// Call the returned Shutdown before exiting so buffered telemetry is sent.
func Setup(ctx context.Context) (Shutdown, error) {
	stdout := slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo})
	stdoutLogger := slog.New(stdout)

	if os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT") == "" {
		slog.SetDefault(stdoutLogger)
		return func(context.Context) error { return nil }, nil
	}

	// The SDK reports its own failures (e.g. the collector is unreachable)
	// through this handler. Send them to stdout only: routing them through the
	// OTLP log pipeline would feed export failures back into the exporter.
	otel.SetErrorHandler(otel.ErrorHandlerFunc(func(err error) {
		stdoutLogger.Warn("opentelemetry error", "error", err)
	}))

	res, err := newResource(ctx)
	if err != nil {
		return nil, fmt.Errorf("telemetry: resource: %w", err)
	}

	metricExporter, err := otlpmetrichttp.New(ctx)
	if err != nil {
		return nil, fmt.Errorf("telemetry: metric exporter: %w", err)
	}
	meterProvider := sdkmetric.NewMeterProvider(
		sdkmetric.WithResource(res),
		sdkmetric.WithReader(sdkmetric.NewPeriodicReader(metricExporter)),
	)
	otel.SetMeterProvider(meterProvider)

	logExporter, err := otlploghttp.New(ctx)
	if err != nil {
		return nil, errors.Join(fmt.Errorf("telemetry: log exporter: %w", err), meterProvider.Shutdown(ctx))
	}
	loggerProvider := sdklog.NewLoggerProvider(
		sdklog.WithResource(res),
		sdklog.WithProcessor(sdklog.NewBatchProcessor(logExporter)),
	)
	global.SetLoggerProvider(loggerProvider)

	// Every log line goes to stdout (for `docker logs`) and to OTLP (for Loki).
	// slog.SetDefault also routes the standard library's log package through
	// this handler, so logs from dependencies that use it are exported too.
	otlp := otelslog.NewHandler(scopeName, otelslog.WithLoggerProvider(loggerProvider))
	slog.SetDefault(slog.New(fanoutHandler{stdout, otlp}))

	return func(ctx context.Context) error {
		return errors.Join(meterProvider.Shutdown(ctx), loggerProvider.Shutdown(ctx))
	}, nil
}

// newResource describes this process. OTEL_SERVICE_NAME and
// OTEL_RESOURCE_ATTRIBUTES take precedence over the defaults set here.
func newResource(ctx context.Context) (*resource.Resource, error) {
	opts := []resource.Option{
		resource.WithAttributes(semconv.ServiceName(defaultServiceName)),
		resource.WithTelemetrySDK(),
	}
	// SERVICE_VERSION is baked into the image at build time (the git SHA).
	if version := os.Getenv("SERVICE_VERSION"); version != "" {
		opts = append(opts, resource.WithAttributes(semconv.ServiceVersion(version)))
	}
	opts = append(opts, resource.WithFromEnv())
	return resource.New(ctx, opts...)
}

// fanoutHandler sends each log record to every handler that accepts its level.
type fanoutHandler []slog.Handler

func (f fanoutHandler) Enabled(ctx context.Context, level slog.Level) bool {
	for _, h := range f {
		if h.Enabled(ctx, level) {
			return true
		}
	}
	return false
}

func (f fanoutHandler) Handle(ctx context.Context, r slog.Record) error {
	var errs []error
	for _, h := range f {
		if h.Enabled(ctx, r.Level) {
			errs = append(errs, h.Handle(ctx, r.Clone()))
		}
	}
	return errors.Join(errs...)
}

func (f fanoutHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	out := make(fanoutHandler, len(f))
	for i, h := range f {
		out[i] = h.WithAttrs(attrs)
	}
	return out
}

func (f fanoutHandler) WithGroup(name string) slog.Handler {
	out := make(fanoutHandler, len(f))
	for i, h := range f {
		out[i] = h.WithGroup(name)
	}
	return out
}
