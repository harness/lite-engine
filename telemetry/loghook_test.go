package telemetry

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	otellog "go.opentelemetry.io/otel/log"
	"go.opentelemetry.io/otel/log/embedded"
	sdklog "go.opentelemetry.io/otel/sdk/log"

	"github.com/harness/lite-engine/engine/spec"
)

const knownEvent = "api: successfully completed the stage setup"

// exportedLog is the plain-data view of a log record received by the exporter.
type exportedLog struct {
	body     string
	severity otellog.Severity
	ts       time.Time
	attrs    map[string]string
}

type captureExporter struct {
	mu   sync.Mutex
	logs []exportedLog
}

func (c *captureExporter) Export(_ context.Context, records []sdklog.Record) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	for i := range records {
		r := &records[i]
		l := exportedLog{body: r.Body().AsString(), severity: r.Severity(), ts: r.Timestamp(), attrs: map[string]string{}}
		r.WalkAttributes(func(kv attribute.KeyValue) bool {
			l.attrs[string(kv.Key)] = kv.Value.String()
			return true
		})
		c.logs = append(c.logs, l)
	}
	return nil
}
func (*captureExporter) Shutdown(context.Context) error   { return nil }
func (*captureExporter) ForceFlush(context.Context) error { return nil }

func (c *captureExporter) snapshot() []exportedLog {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]exportedLog(nil), c.logs...)
}

func newHookHarness(t *testing.T, minLevel logrus.Level) (*logrus.Logger, *captureExporter) {
	t.Helper()
	exp := &captureExporter{}
	provider := sdklog.NewLoggerProvider(sdklog.WithProcessor(sdklog.NewSimpleProcessor(exp)))
	t.Cleanup(func() { _ = provider.Shutdown(context.Background()) })

	logger := logrus.New()
	logger.SetOutput(discard{})
	logger.SetLevel(logrus.TraceLevel)
	logger.AddHook(newLogHook(provider.Logger("test"), "vm-7", minLevel))
	return logger, exp
}

type discard struct{}

func (discard) Write(p []byte) (int, error) { return len(p), nil }

func TestLogHook_ShipsMessageSeverityTimestampAndFields(t *testing.T) {
	logger, exp := newHookHarness(t, logrus.InfoLevel)
	when := time.Date(2026, 11, 24, 10, 0, 0, 0, time.UTC)

	logger.WithTime(when).WithFields(logrus.Fields{fieldStepID: "build", "attempt": 3, fieldError: errors.New("503")}).Warn(knownEvent)

	logs := exp.snapshot()
	require.Len(t, logs, 1)
	assert.Equal(t, knownEvent, logs[0].body)
	assert.Equal(t, otellog.SeverityWarn, logs[0].severity)
	assert.True(t, when.Equal(logs[0].ts))
	assert.Equal(t, "build", logs[0].attrs[fieldStepID])
	assert.Equal(t, "3", logs[0].attrs["attempt"])
	assert.Equal(t, string(errCategoryOther), logs[0].attrs[fieldError], "errors ship as a category, never as their message")
}

func TestLogHook_MapsEveryLogrusLevel(t *testing.T) {
	logger, exp := newHookHarness(t, logrus.TraceLevel)

	logger.Trace("t")
	logger.Debug("d")
	logger.Info("i")
	logger.Warn("w")
	logger.Error("e")

	var got []otellog.Severity
	for _, l := range exp.snapshot() {
		got = append(got, l.severity)
	}
	assert.Equal(t, []otellog.Severity{
		otellog.SeverityTrace, otellog.SeverityDebug, otellog.SeverityInfo, otellog.SeverityWarn, otellog.SeverityError,
	}, got)
}

func TestLogHook_AlwaysCarriesTheVMIdentityAndFieldsCannotSpoofIt(t *testing.T) {
	logger, exp := newHookHarness(t, logrus.InfoLevel)

	logger.Info("plain")
	logger.WithField("vm_id", "someone-else").Info("spoof attempt")

	logs := exp.snapshot()
	require.Len(t, logs, 2)
	assert.Equal(t, "vm-7", logs[0].attrs["vm_id"])
	assert.Equal(t, "vm-7", logs[1].attrs["vm_id"])
}

func TestLogHook_DropsLevelsBelowTheMinimum(t *testing.T) {
	logger, exp := newHookHarness(t, logrus.InfoLevel)

	logger.Debug("noise")
	logger.Trace("more noise")
	logger.Info(knownEvent)

	logs := exp.snapshot()
	require.Len(t, logs, 1)
	assert.Equal(t, knownEvent, logs[0].body)
}

// Telemetry's own diagnostics (export failures) are logged through logrus too;
// shipping them would feed failures back into the failing pipe forever.
func TestLogHook_DoesNotShipTelemetryDiagnostics(t *testing.T) {
	logger, exp := newHookHarness(t, logrus.InfoLevel)

	logger.WithField(diagnosticField, true).Warn("otlp export failed")
	logger.Info(knownEvent)

	logs := exp.snapshot()
	require.Len(t, logs, 1)
	assert.Equal(t, knownEvent, logs[0].body)
}

type panickingLogger struct{ embedded.Logger }

func (panickingLogger) Emit(context.Context, otellog.Record)                    { panic("boom") }
func (panickingLogger) Enabled(context.Context, otellog.EnabledParameters) bool { return true }

func TestLogHook_BackendPanicNeverReachesTheLoggingCaller(t *testing.T) {
	logger := logrus.New()
	logger.SetOutput(discard{})
	logger.AddHook(newLogHook(panickingLogger{}, "vm-7", logrus.InfoLevel))

	require.NotPanics(t, func() { logger.Info("still works") })
}

// blockingExporter simulates an OTLP endpoint that accepts the connection and
// never answers.
type blockingExporter struct{ release chan struct{} }

func (b *blockingExporter) Export(ctx context.Context, _ []sdklog.Record) error {
	select {
	case <-b.release:
	case <-ctx.Done():
	}
	return ctx.Err()
}
func (*blockingExporter) Shutdown(context.Context) error   { return nil }
func (*blockingExporter) ForceFlush(context.Context) error { return nil }

// The unreachable-OTLP guarantee for logs: with the exporter stuck and the
// queue full, logging must stay fast (excess records are dropped, not queued
// behind the caller).
func TestLogHook_StuckExporterNeverBlocksLogging(t *testing.T) {
	exp := &blockingExporter{release: make(chan struct{})}
	defer close(exp.release)
	provider := sdklog.NewLoggerProvider(sdklog.WithProcessor(sdklog.NewBatchProcessor(exp,
		sdklog.WithMaxQueueSize(8), sdklog.WithExportMaxBatchSize(4), sdklog.WithExportTimeout(time.Minute))))
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = provider.Shutdown(ctx)
	}()
	logger := logrus.New()
	logger.SetOutput(discard{})
	logger.AddHook(newLogHook(provider.Logger("test"), "vm-7", logrus.InfoLevel))

	done := make(chan struct{})
	go func() {
		defer close(done)
		for range 5000 {
			logger.Info("flood")
		}
	}()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("logging blocked behind a stuck OTLP exporter")
	}
}

// Race: many goroutines log concurrently through one hook. Run with -race.
func TestLogHook_ConcurrentLoggingIsRaceFree(t *testing.T) {
	logger, exp := newHookHarness(t, logrus.InfoLevel)

	const workers, per = 8, 100
	var wg sync.WaitGroup
	for w := range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range per {
				logger.WithFields(logrus.Fields{"worker": w, "k": "v"}).Info("concurrent")
			}
		}()
	}
	wg.Wait()

	assert.Len(t, exp.snapshot(), workers*per)
}

// ---- what a log record may carry out of the VM ---------------------------------

func TestLogHook_ShipsOnlyAllowlistedFields(t *testing.T) {
	logger, exp := newHookHarness(t, logrus.InfoLevel)

	logger.WithFields(logrus.Fields{
		fieldStepID:   "step_1",
		"error":       errors.New("503"),
		"cfg":         "should not leave the VM",
		"my_password": "hunter2",
		"token":       "abc123",
	}).Warn("something happened")

	logs := exp.snapshot()
	require.Len(t, logs, 1)
	assert.Equal(t, "step_1", logs[0].attrs[fieldStepID])
	assert.Equal(t, string(errCategoryOther), logs[0].attrs[fieldError])
	assert.Equal(t, "vm-7", logs[0].attrs["vm_id"])
	assert.NotContains(t, logs[0].attrs, "cfg")
	assert.NotContains(t, logs[0].attrs, "my_password")
	assert.NotContains(t, logs[0].attrs, "token")
}

func TestLogHook_AFieldIsDroppedByDefaultUntilItIsAllowlisted(t *testing.T) {
	logger, exp := newHookHarness(t, logrus.InfoLevel)

	logger.WithField("brand_new_field", "v").Info("new code path")

	logs := exp.snapshot()
	require.Len(t, logs, 1)
	assert.NotContains(t, logs[0].attrs, "brand_new_field", "default deny: new fields do not ship by accident")
}

// The failed-setup path logs the whole PipelineConfig as the "cfg" field. It
// carries env values, the mTLS client key, proxy credentials and files such as
// .netrc, none of which may be exported.
func TestLogHook_FailedSetupConfigNeverLeavesTheVM(t *testing.T) {
	logger, exp := newHookHarness(t, logrus.InfoLevel)
	cfg := &spec.PipelineConfig{
		Envs:        map[string]string{"MY_TOKEN": "env-secret-value"},
		MtlsConfig:  spec.MtlsConfig{ClientCert: "CLIENT-CERT", ClientCertKey: "-----PRIVATE-KEY-VALUE-----"},
		EgressProxy: &spec.EgressProxyConfig{ProxyURL: "http://proxy", Username: "u", Password: "proxy-password"},
		Files:       []*spec.File{{Path: "/root/.netrc", Data: "machine x login y password netrc-password"}},
	}

	logger.WithField(fieldError, errors.New("setup failed")).WithField("cfg", cfg).Info("api: failed stage setup")

	logs := exp.snapshot()
	require.Len(t, logs, 1)
	wire := logs[0].body + fmt.Sprint(logs[0].attrs)
	for _, secret := range []string{"env-secret-value", "PRIVATE-KEY-VALUE", "CLIENT-CERT", "proxy-password", "netrc-password"} {
		assert.NotContains(t, wire, secret)
	}
	assert.Equal(t, string(errCategoryOther), logs[0].attrs[fieldError], "the failure is still reported, as a category")
}

func TestLogHook_ShipsTheWatchdogFields(t *testing.T) {
	logger, exp := newHookHarness(t, logrus.InfoLevel)

	logger.WithFields(logrus.Fields{fieldResource: "goroutines", fieldValue: 1500, fieldLimit: 1000, fieldReminder: true}).
		Warn(resourceOverLimitMessage)

	logs := exp.snapshot()
	require.Len(t, logs, 1)
	assert.Equal(t, "goroutines", logs[0].attrs[fieldResource])
	assert.Equal(t, "1500", logs[0].attrs[fieldValue])
	assert.Equal(t, "1000", logs[0].attrs[fieldLimit])
	assert.Equal(t, "true", logs[0].attrs[fieldReminder])
}

func TestLogHook_BoundsTheSizeOfEachAttribute(t *testing.T) {
	logger, exp := newHookHarness(t, logrus.InfoLevel)

	logger.WithField("key", strings.Repeat("x", 10*maxAttributeLen)).Warn("huge value")

	logs := exp.snapshot()
	require.Len(t, logs, 1)
	assert.LessOrEqual(t, len(logs[0].attrs["key"]), maxAttributeLen+len(truncationMarker))
	assert.True(t, strings.HasSuffix(logs[0].attrs["key"], truncationMarker))
}

func TestLogHook_TruncationKeepsValidUTF8(t *testing.T) {
	logger, exp := newHookHarness(t, logrus.InfoLevel)

	logger.WithField("key", strings.Repeat("é", maxAttributeLen)).Warn("multibyte")

	logs := exp.snapshot()
	require.Len(t, logs, 1)
	assert.True(t, utf8.ValidString(logs[0].attrs["key"]))
}

func TestLogHook_ShortValuesAreNotTouched(t *testing.T) {
	logger, exp := newHookHarness(t, logrus.InfoLevel)

	logger.WithField("key", "short").Warn("fine")

	assert.Equal(t, "short", exp.snapshot()[0].attrs["key"])
}

// The log-upload path logs the transport error, whose text is the full signed
// URL. Query strings, tokens and hostnames in error text must never be shipped.
func TestLogHook_ErrorsShipAsACategoryNotAsText(t *testing.T) {
	logger, exp := newHookHarness(t, logrus.InfoLevel)
	signed := &url.Error{Op: "Put", URL: "https://store.example.com/blob?sig=SECRET-SIGNATURE&token=SECRET-TOKEN", Err: context.DeadlineExceeded}

	logger.WithField(fieldError, signed).Warn(knownEvent)
	logger.WithField(fieldError, "Put https://store.example.com/blob?sig=SECRET-SIGNATURE: connection refused").Warn(knownEvent)

	logs := exp.snapshot()
	require.Len(t, logs, 2)
	assert.Equal(t, string(errCategoryTimeout), logs[0].attrs[fieldError])
	assert.Equal(t, string(errCategoryConnectionRefused), logs[1].attrs[fieldError])
	for _, l := range logs {
		assert.NotContains(t, fmt.Sprint(l.attrs), "SECRET")
		assert.NotContains(t, fmt.Sprint(l.attrs), "store.example.com")
	}
}

// ---- message bodies ------------------------------------------------------------

func TestLogHook_MessagesShipInFull(t *testing.T) {
	logger, exp := newHookHarness(t, logrus.InfoLevel)

	logger.Warnf("failed to install git: fetch %q: %v", "/home/runner/_plugins/plugin", errors.New("exit 1"))
	logger.Info("downloading plugin from /home/runner/_plugins/plugin")

	logs := exp.snapshot()
	require.Len(t, logs, 2)
	assert.Equal(t, `failed to install git: fetch "/home/runner/_plugins/plugin": exit 1`, logs[0].body)
	assert.Equal(t, "downloading plugin from /home/runner/_plugins/plugin", logs[1].body)
}

func TestLogHook_VeryLongMessagesAreBounded(t *testing.T) {
	logger, exp := newHookHarness(t, logrus.InfoLevel)

	logger.Info(strings.Repeat("x", 10*maxAttributeLen))

	logs := exp.snapshot()
	require.Len(t, logs, 1)
	assert.LessOrEqual(t, len(logs[0].body), maxAttributeLen+len(truncationMarker))
	assert.True(t, strings.HasSuffix(logs[0].body, truncationMarker))
}

// panic values are arbitrary: they can be an error carrying a URL or a string
// built from customer data. They ship as a category.
func TestLogHook_PanicValuesShipAsACategory(t *testing.T) {
	logger, exp := newHookHarness(t, logrus.InfoLevel)

	logger.WithField("panic", "boom: https://x.example.com/?sig=SECRET").Error("Goroutine panic recovered")
	logger.WithField("panic", errors.New("https://x.example.com/?sig=SECRET: connection refused")).Error("Goroutine panic recovered")
	var arr []int
	idx := 5
	func() {
		defer func() { logger.WithField("panic", recover()).Error("Goroutine panic recovered") }()
		_ = arr[idx]
	}()

	logs := exp.snapshot()
	require.Len(t, logs, 3)
	assert.Equal(t, string(errCategoryOther), logs[0].attrs["panic"])
	assert.Equal(t, string(errCategoryConnectionRefused), logs[1].attrs["panic"])
	assert.Equal(t, string(errCategoryRuntimePanic), logs[2].attrs["panic"])
	for _, l := range logs {
		assert.NotContains(t, fmt.Sprint(l.attrs), "SECRET")
	}
}

// Names a customer gives their steps and streams are theirs; the id identifies.
func TestLogHook_CustomerChosenNamesDoNotShip(t *testing.T) {
	logger, exp := newHookHarness(t, logrus.InfoLevel)

	logger.WithFields(logrus.Fields{"step": "deploy-for-ACME-corp", "name": "ACME secret job", fieldStepID: "s1"}).Warn(knownEvent)

	attrs := exp.snapshot()[0].attrs
	assert.Equal(t, "s1", attrs[fieldStepID])
	assert.NotContains(t, attrs, "step")
	assert.NotContains(t, attrs, "name")
}
