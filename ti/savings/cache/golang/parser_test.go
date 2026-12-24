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

// JSON field names reused across savings-report test payloads (goconst).
const (
	jsonVersion     = "version"
	jsonGets        = "gets"
	jsonHits        = "hits"
	jsonMisses      = "misses"
	jsonPuts        = "puts"
	jsonDurationMs  = "duration_ms"
	envGoReportPath = "HARNESS_GO_CACHE_REPORT_PATH"
)

// clearHarnessScopeEnvs clears plan/stage/build scope env that CI injects
// (e.g. HARNESS_STAGE_ID=Test from the droneLiteEngine "Test" stage). Left set,
// those values compose into executionScope and break exec-only unit tests.
func clearHarnessScopeEnvs(t *testing.T) {
	t.Helper()
	t.Setenv("HARNESS_EXECUTION_ID", "")
	t.Setenv("HARNESS_STAGE_ID", "")
	t.Setenv("HARNESS_BUILD_ID", "")
}

func TestParseSavings_Optimized(t *testing.T) {
	workspace := t.TempDir()
	reportPath := filepath.Join(workspace, ".harness", "go-cache-report.json")
	if err := os.MkdirAll(filepath.Dir(reportPath), 0755); err != nil {
		t.Fatal(err)
	}
	payload := map[string]any{
		jsonVersion:          1,
		"mode":               "bundled",
		jsonGets:             10,
		jsonHits:             8,
		jsonMisses:           2,
		jsonPuts:             1,
		"bytes_restored":     1000,
		"bytes_stored":       100,
		jsonDurationMs:       1500,
		"started_at_unix_ms": 1,
		"ended_at_unix_ms":   2,
	}
	data, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(reportPath, data, 0o600); err != nil {
		t.Fatal(err)
	}

	state, reports, duration, err := ParseSavings(workspace, logrus.New(), nil)
	if err != nil {
		t.Fatalf("ParseSavings error: %v", err)
	}
	if state != types.OPTIMIZED {
		t.Fatalf("state = %s, want OPTIMIZED", state)
	}
	if len(reports) != 1 || reports[0].Hits != 8 {
		t.Fatalf("unexpected reports: %+v", reports)
	}
	if duration != 1500 {
		t.Fatalf("duration = %d, want 1500", duration)
	}
}

func TestParseSavings_DisabledWhenMissing(t *testing.T) {
	state, reports, duration, err := ParseSavings(t.TempDir(), logrus.New(), nil)
	if err == nil {
		t.Fatal("expected error when report missing")
	}
	if state != types.DISABLED {
		t.Fatalf("state = %s, want DISABLED", state)
	}
	if len(reports) != 0 {
		t.Fatalf("unexpected reports: %+v", reports)
	}
	if duration != 0 {
		t.Fatalf("duration = %d, want 0", duration)
	}
}

func TestIsolateSharedTmpForLocalInfra(t *testing.T) {
	clearHarnessScopeEnvs(t)
	t.Setenv("HARNESS_EXECUTION_ID", "exec-abc")
	if got, want := isolateSharedTmp("/tmp/"), "/tmp/harness/exec-abc"; got != want {
		t.Fatalf("isolateSharedTmp(/tmp/) = %q, want %q", got, want)
	}
	if got := isolateSharedTmp("/addon/tmp"); got != "/addon/tmp" {
		t.Fatalf("isolateSharedTmp(/addon/tmp) = %q, want /addon/tmp", got)
	}
}

// TestParseSavings_CloudVMStepEnvsFindsIsolatedReport reproduces the Cloud VM
// failure mode: go-cache-proxy writes under /tmp/harness/<exec>/ using step env,
// while the lite-engine process itself does not have HARNESS_TMP_PATH set.
func TestParseSavings_CloudVMStepEnvsFindsIsolatedReport(t *testing.T) {
	clearHarnessScopeEnvs(t)
	t.Setenv("HARNESS_TMP_PATH", "")
	t.Setenv(envGoReportPath, "")
	orig := sharedEngineVolPath
	sharedEngineVolPath = func(map[string]string) string { return filepath.Join(t.TempDir(), "missing-engine") }
	t.Cleanup(func() { sharedEngineVolPath = orig })

	execID := "ci18519-go-savings-ut"
	reportDir := "/tmp/harness/" + execID
	if err := os.MkdirAll(reportDir, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(reportDir) })

	reportPath := filepath.Join(reportDir, "go-cache-report.json")
	payload := map[string]any{
		jsonVersion:    1,
		jsonGets:       4,
		jsonHits:       3,
		jsonMisses:     1,
		jsonPuts:       0,
		jsonDurationMs: 900,
	}
	data, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(reportPath, data, 0o600); err != nil {
		t.Fatal(err)
	}

	// Without step envs (and with empty process env), report is not found.
	if _, _, _, err := ParseSavings(t.TempDir(), logrus.New(), nil); err == nil {
		t.Fatal("expected miss when process env and step envs are both empty")
	}

	// Step envs alone are enough — mirrors ParseAndUploadSavings(r.Envs).
	stepEnvs := map[string]string{
		"HARNESS_TMP_PATH":     "/tmp/",
		"HARNESS_EXECUTION_ID": execID,
	}
	state, reports, duration, err := ParseSavings(t.TempDir(), logrus.New(), stepEnvs)
	if err != nil {
		t.Fatalf("ParseSavings with step envs error: %v", err)
	}
	if state != types.OPTIMIZED {
		t.Fatalf("state = %s, want OPTIMIZED", state)
	}
	if len(reports) != 1 || reports[0].Hits != 3 {
		t.Fatalf("unexpected reports: %+v", reports)
	}
	if duration != 900 {
		t.Fatalf("duration = %d, want 900", duration)
	}
}

func TestIsolateSharedTmpWithEnvs_PrefersStepExecutionID(t *testing.T) {
	clearHarnessScopeEnvs(t)
	t.Setenv("HARNESS_EXECUTION_ID", "process-exec-id")
	got := isolateSharedTmpWithEnvs("/tmp/", map[string]string{
		"HARNESS_EXECUTION_ID": "step-exec-id",
	})
	want := "/tmp/harness/step-exec-id"
	if got != want {
		t.Fatalf("isolateSharedTmpWithEnvs = %q, want %q", got, want)
	}
}

func TestEnvValue_PrefersStepEnvs(t *testing.T) {
	t.Setenv("HARNESS_TMP_PATH", "/from-process")
	if got := envValue(map[string]string{"HARNESS_TMP_PATH": "/from-step"}, "HARNESS_TMP_PATH"); got != "/from-step" {
		t.Fatalf("got %q, want /from-step", got)
	}
	if got := envValue(nil, "HARNESS_TMP_PATH"); got != "/from-process" {
		t.Fatalf("got %q, want /from-process", got)
	}
	if got := envValue(map[string]string{"HARNESS_TMP_PATH": "  "}, "HARNESS_TMP_PATH"); got != "/from-process" {
		t.Fatalf("blank step env should fall back, got %q", got)
	}
}

func TestDefaultSharedEngineVolPath(t *testing.T) {
	clearHarnessScopeEnvs(t)
	t.Setenv("HARNESS_WORKDIR", "")
	got := defaultSharedEngineVolPath(nil)
	if got != "/tmp/engine" && got != `C:\tmp\engine` && got != `\tmp\engine` {
		t.Fatalf("defaultSharedEngineVolPath(nil) = %q, want canonical engine path", got)
	}
	// When workdir/tmp/engine exists and canonical paths do not, prefer workdir.
	// On developer machines /tmp/engine often exists — accept either.
	workdir := t.TempDir()
	eng := filepath.Join(workdir, "tmp", "engine")
	if err := os.MkdirAll(eng, 0o755); err != nil {
		t.Fatal(err)
	}
	got = defaultSharedEngineVolPath(map[string]string{"HARNESS_WORKDIR": workdir})
	if got != eng && got != "/tmp/engine" && got != `C:\tmp\engine` && got != `\tmp\engine` {
		t.Fatalf("defaultSharedEngineVolPath(envs) = %q, want %q or canonical", got, eng)
	}

	// A canonical engine directory may exist but be empty on local Docker
	// runners. Prefer the workdir engine directory containing this execution's
	// report so savings are not silently skipped.
	report := filepath.Join(eng, "harness", "exec-local", "go-cache-report.json")
	if err := os.MkdirAll(filepath.Dir(report), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(report, []byte(`{"version":1}`), 0o600); err != nil {
		t.Fatal(err)
	}
	got = selectSharedEngineVolPath(map[string]string{
		"HARNESS_WORKDIR":      workdir,
		"HARNESS_EXECUTION_ID": "exec-local",
	}, []string{filepath.Join(workdir, "missing-canonical-engine"), eng})
	if got != eng {
		t.Fatalf("selectSharedEngineVolPath(scoped report) = %q, want %q", got, eng)
	}
}

// TestParseSavings_SharedEngineVolFindsReport covers CI-25598: go-cache-proxy
// writes under /tmp/engine (LE shared vol) so containerized hosted/VM steps
// remain visible to host-side lite-engine after the step exits. Legacy flat
// path remains readable for older cache-proxy builds.
func TestParseSavings_SharedEngineVolFindsReport(t *testing.T) {
	t.Setenv("HARNESS_TMP_PATH", "")
	t.Setenv(envGoReportPath, "")
	// Flat shared-engine path is only consulted when scope is "unknown".
	// Clear every scope env — CI runners often inject STAGE_ID/BUILD_ID.
	t.Setenv("HARNESS_EXECUTION_ID", "")
	t.Setenv("HARNESS_STAGE_ID", "")
	t.Setenv("HARNESS_BUILD_ID", "")

	engine := t.TempDir()
	orig := sharedEngineVolPath
	sharedEngineVolPath = func(map[string]string) string { return engine }
	t.Cleanup(func() { sharedEngineVolPath = orig })

	reportPath := filepath.Join(engine, "go-cache-report.json")
	payload := map[string]any{
		jsonVersion:    1,
		jsonGets:       5,
		jsonHits:       4,
		jsonMisses:     1,
		jsonPuts:       0,
		jsonDurationMs: 700,
	}
	data, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(reportPath, data, 0o600); err != nil {
		t.Fatal(err)
	}

	state, reports, duration, err := ParseSavings(t.TempDir(), logrus.New(), nil)
	if err != nil {
		t.Fatalf("ParseSavings error: %v", err)
	}
	if state != types.OPTIMIZED {
		t.Fatalf("state = %s, want OPTIMIZED", state)
	}
	if len(reports) != 1 || reports[0].Hits != 4 {
		t.Fatalf("unexpected reports: %+v", reports)
	}
	if duration != 700 {
		t.Fatalf("duration = %d, want 700", duration)
	}
	if _, err := os.Stat(reportPath); !os.IsNotExist(err) {
		t.Fatalf("expected report to be removed after parse, err=%v", err)
	}
}

// TestParseSavings_SharedEngineVolScopedReport covers per-execution nesting
// under engine/harness/<executionId>/go-cache-report.json.
func TestParseSavings_SharedEngineVolScopedReport(t *testing.T) {
	clearHarnessScopeEnvs(t)
	t.Setenv("HARNESS_TMP_PATH", "")
	t.Setenv(envGoReportPath, "")
	t.Setenv("HARNESS_EXECUTION_ID", "exec-scoped")

	engine := t.TempDir()
	orig := sharedEngineVolPath
	sharedEngineVolPath = func(map[string]string) string { return engine }
	t.Cleanup(func() { sharedEngineVolPath = orig })

	reportPath := filepath.Join(engine, "harness", "exec-scoped", "go-cache-report.json")
	if err := os.MkdirAll(filepath.Dir(reportPath), 0o755); err != nil {
		t.Fatal(err)
	}
	payload := map[string]any{
		jsonVersion:    1,
		jsonGets:       10,
		jsonHits:       8,
		jsonMisses:     2,
		jsonPuts:       0,
		jsonDurationMs: 420,
	}
	data, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(reportPath, data, 0o600); err != nil {
		t.Fatal(err)
	}

	state, reports, duration, err := ParseSavings(t.TempDir(), logrus.New(), map[string]string{
		"HARNESS_EXECUTION_ID": "exec-scoped",
	})
	if err != nil {
		t.Fatalf("ParseSavings error: %v", err)
	}
	if state != types.OPTIMIZED {
		t.Fatalf("state = %s, want OPTIMIZED", state)
	}
	if len(reports) != 1 || reports[0].Hits != 8 {
		t.Fatalf("unexpected reports: %+v", reports)
	}
	if duration != 420 {
		t.Fatalf("duration = %d, want 420", duration)
	}
	if _, err := os.Stat(reportPath); !os.IsNotExist(err) {
		t.Fatalf("expected scoped report removed after parse, err=%v", err)
	}
}

func TestFindReportFiles_EngineScopedAndFlat(t *testing.T) {
	t.Setenv("HARNESS_TMP_PATH", "")
	t.Setenv(envGoReportPath, "")
	t.Setenv("HARNESS_EXECUTION_ID", "")
	t.Setenv("HARNESS_STAGE_ID", "")
	t.Setenv("HARNESS_BUILD_ID", "")
	engine := t.TempDir()
	orig := sharedEngineVolPath
	sharedEngineVolPath = func(map[string]string) string { return engine }
	t.Cleanup(func() { sharedEngineVolPath = orig })

	// Flat path is only consulted when scope is "unknown" (no execution id).
	scoped := filepath.Join(engine, "harness", "unknown", "go-cache-report.json")
	flat := filepath.Join(engine, "go-cache-report.json")
	if err := os.MkdirAll(filepath.Dir(scoped), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{scoped, flat} {
		if err := os.WriteFile(p, []byte(`{"version":1}`), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	files := findReportFiles("", nil)
	if len(files) < 2 {
		t.Fatalf("expected scoped+flat candidates for unknown scope, got %v", files)
	}
}

func TestFindReportFiles_KnownScopeSkipsSharedFlat(t *testing.T) {
	clearHarnessScopeEnvs(t)
	t.Setenv("HARNESS_TMP_PATH", "")
	t.Setenv(envGoReportPath, "")
	engine := t.TempDir()
	orig := sharedEngineVolPath
	sharedEngineVolPath = func(map[string]string) string { return engine }
	t.Cleanup(func() { sharedEngineVolPath = orig })

	scoped := filepath.Join(engine, "harness", "exec-1", "go-cache-report.json")
	flat := filepath.Join(engine, "go-cache-report.json")
	if err := os.MkdirAll(filepath.Dir(scoped), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{scoped, flat} {
		if err := os.WriteFile(p, []byte(`{"version":1}`), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	files := findReportFiles("", map[string]string{"HARNESS_EXECUTION_ID": "exec-1"})
	for _, f := range files {
		if filepath.Clean(f) == filepath.Clean(flat) {
			t.Fatalf("known scope must not pick shared flat report: %v", files)
		}
	}
}

func TestFindReportFiles_IgnoresSiblingExecutionScopes(t *testing.T) {
	clearHarnessScopeEnvs(t)
	t.Setenv("HARNESS_TMP_PATH", "")
	t.Setenv(envGoReportPath, "")
	engine := t.TempDir()
	orig := sharedEngineVolPath
	sharedEngineVolPath = func(map[string]string) string { return engine }
	t.Cleanup(func() { sharedEngineVolPath = orig })

	mine := filepath.Join(engine, "harness", "exec-mine", "go-cache-report.json")
	sibling := filepath.Join(engine, "harness", "exec-sibling", "go-cache-report.json")
	for _, p := range []string{mine, sibling} {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(`{"version":1,"gets":1,"hits":1}`), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	files := findReportFiles("", map[string]string{"HARNESS_EXECUTION_ID": "exec-mine"})
	for _, f := range files {
		if filepath.Clean(f) == filepath.Clean(sibling) {
			t.Fatalf("sibling execution report must not be picked up: %v", files)
		}
	}
	state, reports, _, err := ParseSavings(t.TempDir(), logrus.New(), map[string]string{
		"HARNESS_EXECUTION_ID": "exec-mine",
	})
	if err != nil {
		t.Fatalf("ParseSavings: %v", err)
	}
	if state != types.OPTIMIZED || len(reports) != 1 {
		t.Fatalf("state=%s reports=%d", state, len(reports))
	}
	if _, err := os.Stat(sibling); err != nil {
		t.Fatalf("sibling report must remain on disk, err=%v", err)
	}
	if _, err := os.Stat(mine); !os.IsNotExist(err) {
		t.Fatalf("own report should be removed after parse, err=%v", err)
	}
}

func TestFindReportFiles_KnownScopeSkipsSharedUnknown(t *testing.T) {
	t.Setenv("HARNESS_TMP_PATH", "")
	t.Setenv(envGoReportPath, "")
	engine := t.TempDir()
	orig := sharedEngineVolPath
	sharedEngineVolPath = func(map[string]string) string { return engine }
	t.Cleanup(func() { sharedEngineVolPath = orig })

	unknown := filepath.Join(engine, "harness", "unknown", "go-cache-report.json")
	if err := os.MkdirAll(filepath.Dir(unknown), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(unknown, []byte(`{"version":1}`), 0o600); err != nil {
		t.Fatal(err)
	}
	files := findReportFiles("", map[string]string{"HARNESS_EXECUTION_ID": "exec-missing"})
	for _, f := range files {
		if filepath.Clean(f) == filepath.Clean(unknown) {
			t.Fatalf("known scope must not fall back to shared harness/unknown: %v", files)
		}
	}
}

func TestParseSavings_FullRunWhenNoHits(t *testing.T) {
	workspace := t.TempDir()
	reportPath := filepath.Join(workspace, ".harness", "go-cache-report.json")
	if err := os.MkdirAll(filepath.Dir(reportPath), 0755); err != nil {
		t.Fatal(err)
	}
	payload := map[string]any{jsonVersion: 1, jsonGets: 3, jsonHits: 0, jsonMisses: 3, jsonPuts: 2, jsonDurationMs: 100}
	data, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(reportPath, data, 0o600); err != nil {
		t.Fatal(err)
	}
	state, _, _, err := ParseSavings(workspace, logrus.New(), nil)
	if err != nil {
		t.Fatalf("ParseSavings error: %v", err)
	}
	if state != types.FULL_RUN {
		t.Fatalf("state = %s, want FULL_RUN", state)
	}
}

func TestParseSavings_SkipsInvalidJSON(t *testing.T) {
	workspace := t.TempDir()
	reportPath := filepath.Join(workspace, ".harness", "go-cache-report.json")
	if err := os.MkdirAll(filepath.Dir(reportPath), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(reportPath, []byte("not-json"), 0o600); err != nil {
		t.Fatal(err)
	}
	state, reports, _, err := ParseSavings(workspace, logrus.New(), nil)
	if err == nil {
		t.Fatal("expected error when only invalid report exists")
	}
	if state != types.DISABLED || len(reports) != 0 {
		t.Fatalf("state=%s reports=%d", state, len(reports))
	}
}

func TestParseSavings_ExplicitReportPathAndWorkdir(t *testing.T) {
	orig := sharedEngineVolPath
	sharedEngineVolPath = func(map[string]string) string { return filepath.Join(t.TempDir(), "missing") }
	t.Cleanup(func() { sharedEngineVolPath = orig })

	explicit := filepath.Join(t.TempDir(), "explicit.json")
	payload := map[string]any{jsonVersion: 0, jsonGets: 1, jsonHits: 1, jsonDurationMs: 10}
	data, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(explicit, data, 0o600); err != nil {
		t.Fatal(err)
	}
	envs := map[string]string{envGoReportPath: explicit}
	state, reports, _, err := ParseSavings(t.TempDir(), logrus.New(), envs)
	if err != nil {
		t.Fatalf("ParseSavings error: %v", err)
	}
	if state != types.OPTIMIZED || len(reports) != 1 || reports[0].Version != 1 {
		t.Fatalf("unexpected result state=%s reports=%+v", state, reports)
	}

	workdir := t.TempDir()
	wdReport := filepath.Join(workdir, ".harness", "go-cache-report.json")
	if err := os.MkdirAll(filepath.Dir(wdReport), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(wdReport, data, 0o600); err != nil {
		t.Fatal(err)
	}
	state, _, _, err = ParseSavings(t.TempDir(), logrus.New(), map[string]string{"HARNESS_WORKDIR": workdir})
	if err != nil || state != types.OPTIMIZED {
		t.Fatalf("workdir report not found: state=%s err=%v", state, err)
	}
}

func TestGetMetadataFromGoMetrics(t *testing.T) {
	gets, hits := GetMetadataFromGoMetrics(nil)
	if gets != 0 || hits != 0 {
		t.Fatalf("nil metrics: gets=%d hits=%d", gets, hits)
	}
	req := &types.SavingsRequest{}
	req.GoMetrics.Reports = []golangTypes.Report{
		{Gets: 4, Hits: 3},
		{Gets: 2, Hits: 1},
	}
	gets, hits = GetMetadataFromGoMetrics(req)
	if gets != 6 || hits != 4 {
		t.Fatalf("GetMetadataFromGoMetrics = (%d,%d), want (6,4)", gets, hits)
	}
}

func TestExecutionScopeAndSanitize(t *testing.T) {
	t.Setenv("HARNESS_EXECUTION_ID", "")
	t.Setenv("HARNESS_STAGE_ID", "")
	t.Setenv("HARNESS_BUILD_ID", "")
	if got := executionScopeWithEnvs(nil); got != "unknown" {
		t.Fatalf("executionScopeWithEnvs = %q, want unknown", got)
	}
	if sanitizePathElement("  ") != "" {
		t.Fatal("expected blank sanitize to return empty")
	}
	// Parallel stages of one run must not share a scope — composite only, no
	// exec-only fallback that siblings would also read/delete.
	got := executionScopeWithEnvs(map[string]string{
		"HARNESS_EXECUTION_ID": "exec-1",
		"HARNESS_STAGE_ID":     "stage-a",
	})
	if got != "exec-1_stage-a" {
		t.Fatalf("executionScopeWithEnvs = %q, want exec-1_stage-a", got)
	}
	cands := executionScopeCandidates(map[string]string{
		"HARNESS_EXECUTION_ID": "exec-1",
		"HARNESS_STAGE_ID":     "stage-a",
	})
	if len(cands) != 1 || cands[0] != "exec-1_stage-a" {
		t.Fatalf("executionScopeCandidates = %v, want [exec-1_stage-a] only", cands)
	}
}

func TestParseReportFile_DirectoryError(t *testing.T) {
	dir := t.TempDir()
	reportPath := filepath.Join(dir, "go-cache-report.json")
	if err := os.Mkdir(reportPath, 0755); err != nil {
		t.Fatal(err)
	}
	if _, err := parseReportFile(reportPath); err == nil {
		t.Fatal("expected error reading directory as report file")
	}
}

func TestFindReportFiles_DedupesPaths(t *testing.T) {
	orig := sharedEngineVolPath
	sharedEngineVolPath = func(map[string]string) string { return filepath.Join(t.TempDir(), "missing") }
	t.Cleanup(func() { sharedEngineVolPath = orig })

	dir := t.TempDir()
	reportPath := filepath.Join(dir, "go-cache-report.json")
	if err := os.WriteFile(reportPath, []byte(`{"version":1,"gets":1,"hits":1}`), 0o600); err != nil {
		t.Fatal(err)
	}
	// Same path via explicit env and as workspace/.harness would differ; feed explicit twice via env+same file.
	envs := map[string]string{envGoReportPath: reportPath}
	files := findReportFiles(dir, envs)
	if len(files) != 1 {
		t.Fatalf("expected deduped single candidate, got %v", files)
	}
}

// TestFindReportFiles_DedupesAbsAliases covers the Windows dual-path case:
// sharedEngineVolPath=/tmp/engine → \tmp\engine\go-cache-report.json and an
// explicit C:\tmp\... path must collapse to one candidate after Abs+Clean so
// ParseSavings does not remove-then-reopen the same file.
func TestFindReportFiles_DedupesAbsAliases(t *testing.T) {
	dir := t.TempDir()
	reportPath := filepath.Join(dir, "go-cache-report.json")
	if err := os.WriteFile(reportPath, []byte(`{"version":1,"gets":1,"hits":1}`), 0o600); err != nil {
		t.Fatal(err)
	}
	// filepath.Join cleans "." away, so build the alias by concatenation so the
	// raw string differs from reportPath before Abs+Clean (otherwise the test
	// would not catch a plain-string dedup regression).
	alias := dir + string(filepath.Separator) + "." + string(filepath.Separator) + "go-cache-report.json"
	if alias == reportPath {
		t.Fatalf("alias %q must differ textually from reportPath before Abs", alias)
	}
	orig := sharedEngineVolPath
	sharedEngineVolPath = func(map[string]string) string { return dir }
	t.Cleanup(func() { sharedEngineVolPath = orig })

	files := findReportFiles("", map[string]string{envGoReportPath: alias})
	if len(files) != 1 {
		t.Fatalf("expected single Abs-deduped candidate, got %v", files)
	}
	state, _, _, err := ParseSavings("", logrus.New(), map[string]string{envGoReportPath: alias})
	if err != nil {
		t.Fatalf("ParseSavings error: %v", err)
	}
	if state != types.OPTIMIZED {
		t.Fatalf("state=%s, want OPTIMIZED", state)
	}
}

func TestParseSavings_RemoveFailureIsNonFatal(t *testing.T) {
	orig := sharedEngineVolPath
	sharedEngineVolPath = func(map[string]string) string { return filepath.Join(t.TempDir(), "missing") }
	t.Cleanup(func() { sharedEngineVolPath = orig })

	dir := t.TempDir()
	reportPath := filepath.Join(dir, "go-cache-report.json")
	if err := os.WriteFile(reportPath, []byte(`{"version":1,"gets":1,"hits":1}`), 0o600); err != nil {
		t.Fatal(err)
	}
	// Make the parent directory read-only so os.Remove fails (non-IsNotExist).
	// Root (common in CI) can still unlink; probe and skip in that case.
	if err := os.Chmod(dir, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
	if err := os.Remove(reportPath); err == nil {
		t.Skip("os.Remove succeeded on 0555 dir (likely root); cannot exercise remove-failure path")
	}

	state, reports, _, err := ParseSavings(t.TempDir(), logrus.New(), map[string]string{
		envGoReportPath: reportPath,
	})
	if err != nil {
		t.Fatalf("ParseSavings error: %v", err)
	}
	if state != types.OPTIMIZED || len(reports) != 1 {
		t.Fatalf("state=%s reports=%d", state, len(reports))
	}
	// File should still exist because remove failed.
	if _, err := os.Stat(reportPath); err != nil {
		t.Fatalf("expected report to remain after failed remove: %v", err)
	}
}

func TestFindReportFiles_EmptyExplicitSkipped(t *testing.T) {
	orig := sharedEngineVolPath
	sharedEngineVolPath = func(map[string]string) string { return "" }
	t.Cleanup(func() { sharedEngineVolPath = orig })

	files := findReportFiles(t.TempDir(), map[string]string{envGoReportPath: ""})
	if len(files) != 0 {
		t.Fatalf("expected no candidates, got %v", files)
	}
}
