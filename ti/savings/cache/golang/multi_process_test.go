package golang

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/harness/ti-client/types"
	golangTypes "github.com/harness/ti-client/types/cache/golang"
	"github.com/sirupsen/logrus"
)

func TestParseSavingsCombinesUniqueReportsAndDeduplicatesLegacy(t *testing.T) {
	workspace := t.TempDir()
	isolateMultiProcessReportSearch(t, workspace)
	first := golangTypes.Report{
		Version: 1, Mode: "bundled", Gets: 4, Hits: 3, Misses: 1, Puts: 1,
		BytesRestored: 100, BytesStored: 50, DurationMs: 1200,
		StartedAtUnixMs: 1000, EndedAtUnixMs: 2200,
	}
	second := golangTypes.Report{
		Version: 1, Mode: "bundled", Gets: 2, Misses: 2, Puts: 1,
		BytesRestored: 25, BytesStored: 75, DurationMs: 300,
		StartedAtUnixMs: 2300, EndedAtUnixMs: 2600,
	}
	dir := filepath.Join(workspace, ".harness")
	writeMultiProcessReport(t, filepath.Join(dir, "go-cache-report-a.json"), &first)
	writeMultiProcessReport(t, filepath.Join(dir, "go-cache-report-b.json"), &second)
	writeMultiProcessReport(t, filepath.Join(dir, "go-cache-report.json"), &second)
	writeMultiProcessReport(t, filepath.Join(dir, "go-cache-reporting.json"), &golangTypes.Report{
		Version: 1, Gets: 100, Hits: 100, DurationMs: 10000,
	})

	state, reports, duration, err := ParseSavings(workspace, logrus.New(), map[string]string{
		"HARNESS_EXECUTION_ID": "multi-helper",
	})
	if err != nil {
		t.Fatal(err)
	}
	if state != types.OPTIMIZED {
		t.Fatalf("state = %s, want OPTIMIZED from first helper", state)
	}
	if len(reports) != 2 {
		t.Fatalf("parsed %d reports, want two unique helpers without legacy duplicate: %+v", len(reports), reports)
	}
	if duration != 1500 {
		t.Fatalf("duration = %d, want 1500", duration)
	}
	var gets, hits, puts, restored, stored int64
	for _, report := range reports {
		gets += report.Gets
		hits += report.Hits
		puts += report.Puts
		restored += report.BytesRestored
		stored += report.BytesStored
	}
	if gets != 6 || hits != 3 || puts != 2 || restored != 125 || stored != 125 {
		t.Fatalf("unexpected aggregate metrics: gets=%d hits=%d puts=%d restored=%d stored=%d", gets, hits, puts, restored, stored)
	}
	remaining, err := filepath.Glob(filepath.Join(dir, "go-cache-report*.json"))
	if err != nil {
		t.Fatal(err)
	}
	if len(remaining) != 1 || filepath.Base(remaining[0]) != "go-cache-reporting.json" {
		t.Fatalf("unexpected remaining files: %v; want only the unrelated JSON file", remaining)
	}
}

func TestParseSavingsDiscoversUniqueReportsInScopedTmp(t *testing.T) {
	workspace := t.TempDir()
	isolateMultiProcessReportSearch(t, workspace)
	tmpPath := t.TempDir()
	writeMultiProcessReport(t, filepath.Join(tmpPath, "go-cache-report-one.json"), &golangTypes.Report{
		Version: 1, Gets: 1, Hits: 1, DurationMs: 500,
	})
	writeMultiProcessReport(t, filepath.Join(tmpPath, "go-cache-report-two.json"), &golangTypes.Report{
		Version: 1, Gets: 2, Misses: 2, DurationMs: 700,
	})

	state, reports, duration, err := ParseSavings(workspace, logrus.New(), map[string]string{
		"HARNESS_TMP_PATH":     tmpPath,
		"HARNESS_EXECUTION_ID": "exec",
		"HARNESS_STAGE_ID":     "stage",
	})
	if err != nil {
		t.Fatal(err)
	}
	if state != types.OPTIMIZED || len(reports) != 2 || duration != 1200 {
		t.Fatalf("state=%s reports=%d duration=%d, want OPTIMIZED/2/1200", state, len(reports), duration)
	}
}

func TestParseSavingsFallsBackToLegacyWhenUniqueReportIsInvalid(t *testing.T) {
	workspace := t.TempDir()
	isolateMultiProcessReportSearch(t, workspace)
	dir := filepath.Join(workspace, ".harness")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "go-cache-report-invalid.json"), []byte("not-json"), 0o600); err != nil {
		t.Fatal(err)
	}
	legacy := golangTypes.Report{Version: 1, Gets: 3, Hits: 2, Misses: 1, DurationMs: 900}
	writeMultiProcessReport(t, filepath.Join(dir, "go-cache-report.json"), &legacy)

	state, reports, duration, err := ParseSavings(workspace, logrus.New(), map[string]string{
		"HARNESS_EXECUTION_ID": "legacy-fallback",
	})
	if err != nil {
		t.Fatal(err)
	}
	if state != types.OPTIMIZED || len(reports) != 1 || reports[0] != legacy || duration != 900 {
		t.Fatalf("state=%s reports=%+v duration=%d, want valid legacy fallback", state, reports, duration)
	}
}

func TestParseSavingsExplicitPatternNamedLegacyIsDeduplicated(t *testing.T) {
	workspace := t.TempDir()
	isolateMultiProcessReportSearch(t, workspace)
	dir := t.TempDir()
	explicit := filepath.Join(dir, "go-cache-report-custom.json")
	report := golangTypes.Report{
		Version: 1, Gets: 2, Hits: 1, Misses: 1, DurationMs: 400,
		StartedAtUnixMs: 100, EndedAtUnixMs: 500,
	}
	writeMultiProcessReport(t, explicit, &report)
	writeMultiProcessReport(t, filepath.Join(dir, "go-cache-report-unique.json"), &report)

	_, reports, duration, err := ParseSavings(workspace, logrus.New(), map[string]string{
		envGoReportPath:        explicit,
		"HARNESS_EXECUTION_ID": "explicit-pattern",
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(reports) != 1 || reports[0] != report || duration != 400 {
		t.Fatalf("reports=%+v duration=%d, want one deduplicated explicit report", reports, duration)
	}
}

func TestSelectSharedEngineVolPathPrefersUniqueScopedReport(t *testing.T) {
	clearHarnessScopeEnvs(t)
	workdir := t.TempDir()
	canonical := filepath.Join(workdir, "canonical-engine")
	if err := os.MkdirAll(canonical, 0o755); err != nil {
		t.Fatal(err)
	}
	engine := filepath.Join(workdir, "tmp", "engine")
	writeMultiProcessReport(t, filepath.Join(engine, "harness", "exec-unique", "go-cache-report-one.json"), &golangTypes.Report{
		Version: 1, Gets: 1, Hits: 1,
	})
	if got := selectSharedEngineVolPath(map[string]string{
		"HARNESS_WORKDIR":      workdir,
		"HARNESS_EXECUTION_ID": "exec-unique",
	}, []string{canonical, engine}); got != engine {
		t.Fatalf("selectSharedEngineVolPath() = %q, want engine containing unique report %q", got, engine)
	}
}

func isolateMultiProcessReportSearch(t *testing.T, workspace string) {
	t.Helper()
	t.Setenv(envGoReportPath, "")
	t.Setenv("HARNESS_TMP_PATH", "")
	t.Setenv("HARNESS_WORKDIR", workspace)
	t.Setenv("HOME", t.TempDir())
	original := sharedEngineVolPath
	sharedEngineVolPath = func(map[string]string) string {
		return filepath.Join(workspace, "missing-engine")
	}
	t.Cleanup(func() { sharedEngineVolPath = original })
}

func writeMultiProcessReport(t *testing.T, path string, report *golangTypes.Report) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(report)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}
