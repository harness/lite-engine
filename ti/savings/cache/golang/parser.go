package golang

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/harness/ti-client/types"
	golangTypes "github.com/harness/ti-client/types/cache/golang"
	"github.com/mattn/go-zglob"
	"github.com/sirupsen/logrus"
)

const reportPathRegex = "**/.harness/go-cache-report*.json"

// ParseSavings finds and parses Go cache savings reports emitted by go-cache-proxy.
// envs should be the step environment (preferred). Values fall back to os.Getenv
// so setup-time setHarnessEnvs still works when envs is nil.
func ParseSavings(workspace string, log *logrus.Logger, envs map[string]string) (types.IntelligenceExecutionState, []golangTypes.Report, int, error) {
	cacheState := types.DISABLED
	reports := make([]golangTypes.Report, 0)
	totalDurationMs := 0

	files := findReportFiles(workspace, envs)
	if len(files) == 0 {
		return cacheState, reports, totalDurationMs, fmt.Errorf("no go cache reports found")
	}

	addReport := func(report golangTypes.Report) {
		reports = append(reports, report)
		totalDurationMs += int(report.DurationMs)
		if report.Hits > 0 {
			cacheState = types.OPTIMIZED
		} else if (report.Gets > 0 || report.Puts > 0) && cacheState != types.OPTIMIZED {
			cacheState = types.FULL_RUN
		}
	}
	uniqueReports := make(map[golangTypes.Report]struct{})
	legacyReports := make([]golangTypes.Report, 0)
	processed := 0
	for _, file := range files {
		report, err := parseReportFile(file)
		if err != nil {
			log.WithError(err).WithField("file", file).Errorln("failed to parse go cache report")
			continue
		}
		if isUniqueReportFile(file, envs) {
			addReport(*report)
			uniqueReports[*report] = struct{}{}
		} else {
			legacyReports = append(legacyReports, *report)
		}
		if err := os.Remove(file); err != nil && !os.IsNotExist(err) {
			log.WithError(err).Warnf("failed to remove parsed Go cache report %s", file)
		}
		processed++
	}
	for _, legacy := range legacyReports {
		if _, duplicate := uniqueReports[legacy]; duplicate {
			continue
		}
		addReport(legacy)
	}
	if processed == 0 {
		return types.DISABLED, nil, 0, fmt.Errorf("no go cache reports found")
	}
	return cacheState, reports, totalDurationMs, nil
}

func hasUniqueReportFileName(path string) bool {
	base := filepath.Base(path)
	return strings.HasPrefix(base, "go-cache-report-") && strings.HasSuffix(base, ".json")
}

func isUniqueReportFile(path string, envs map[string]string) bool {
	if !hasUniqueReportFileName(path) {
		return false
	}
	// An explicit override remains the legacy report even if its custom name
	// happens to match the unique-file pattern.
	if explicit := envValue(envs, "HARNESS_GO_CACHE_REPORT_PATH"); explicit != "" {
		pathAbs, pathErr := filepath.Abs(path)
		explicitAbs, explicitErr := filepath.Abs(explicit)
		if pathErr == nil && explicitErr == nil && strings.EqualFold(pathAbs, explicitAbs) {
			return false
		}
	}
	return true
}

// defaultSharedEngineVolPath mirrors pipeline.GetSharedVolPath() / harness-cache
// helper_bi.sharedEngineVolPathFn. Prefer an engine directory that exists so
// step-scoped HARNESS_WORKDIR (workspace) does not hide the bind-mounted
// /tmp/engine (Windows: C:\tmp\engine).
func defaultSharedEngineVolPath(envs map[string]string) string {
	candidates := []string{"/tmp/engine", `C:\tmp\engine`, `\tmp\engine`}
	if workdir := envValue(envs, "HARNESS_WORKDIR"); workdir != "" {
		candidates = append(candidates, filepath.Join(workdir, "tmp", "engine"))
	}
	return selectSharedEngineVolPath(envs, candidates)
}

func selectSharedEngineVolPath(envs map[string]string, candidates []string) string {
	scope := executionScopeWithEnvs(envs)
	for _, cand := range candidates {
		if fi, err := os.Stat(cand); err == nil && fi.IsDir() {
			if hasSavingsReportFiles(filepath.Join(cand, "harness", scope)) {
				return cand
			}
		}
	}
	for _, cand := range candidates {
		if fi, err := os.Stat(cand); err == nil && fi.IsDir() {
			return cand
		}
	}
	if workdir := envValue(envs, "HARNESS_WORKDIR"); workdir != "" {
		return filepath.Join(workdir, "tmp", "engine")
	}
	return "/tmp/engine"
}

// sharedEngineVolPath is overridable in tests.
var sharedEngineVolPath = defaultSharedEngineVolPath

func hasSavingsReportFiles(dir string) bool {
	if _, err := os.Stat(filepath.Join(dir, "go-cache-report.json")); err == nil {
		return true
	}
	matches, err := filepath.Glob(filepath.Join(dir, "go-cache-report-*.json"))
	return err == nil && len(matches) > 0
}

func findReportFiles(workspace string, envs map[string]string) []string {
	candidates := make([]string, 0)
	seen := make(map[string]struct{})
	add := func(path string) {
		if path == "" {
			return
		}
		// Canonicalize so Windows aliases of the same file are deduped.
		// Example: HARNESS_GO_CACHE_REPORT_PATH=C:\tmp\engine\go-cache-report.json
		// and sharedEngineVolPath=/tmp/engine → \tmp\engine\go-cache-report.json
		// both resolve to the same path on drive C:. Without Abs, the first
		// successful parse removes the file and the second open errors with
		// "failed to parse go cache report".
		path = filepath.Clean(path)
		if abs, err := filepath.Abs(path); err == nil {
			path = abs
		}
		if _, ok := seen[strings.ToLower(path)]; ok {
			return
		}
		if _, err := os.Stat(path); err == nil {
			seen[strings.ToLower(path)] = struct{}{}
			candidates = append(candidates, path)
		}
	}
	addDir := func(dir string) {
		addReportDir(dir, add)
	}
	if explicit := envValue(envs, "HARNESS_GO_CACHE_REPORT_PATH"); explicit != "" {
		add(explicit)
		addUniqueReportFiles(filepath.Dir(explicit), add)
	}
	addEngineReportFiles(envs, addDir)
	if tmpPath := envValue(envs, "HARNESS_TMP_PATH"); tmpPath != "" {
		isolated := isolateSharedTmpWithEnvs(tmpPath, envs)
		addDir(isolated)
		if isolated != filepath.Clean(tmpPath) {
			_ = os.Remove(filepath.Join(filepath.Clean(tmpPath), "go-cache-report.json"))
			_ = os.Remove(filepath.Join(filepath.Clean(tmpPath), "harness-go-cache-report.json"))
		}
	}
	addWorkspaceReportFiles(workspace, add, addDir)
	if workdir := envValue(envs, "HARNESS_WORKDIR"); workdir != "" {
		addDir(filepath.Join(workdir, ".harness"))
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		addDir(filepath.Join(home, ".harness"))
	}
	return candidates
}

func addUniqueReportFiles(dir string, add func(string)) {
	matches, err := filepath.Glob(filepath.Join(dir, "go-cache-report-*.json"))
	if err == nil {
		for _, match := range matches {
			add(match)
		}
	}
}

func addReportDir(dir string, add func(string)) {
	add(filepath.Join(dir, "go-cache-report.json"))
	addUniqueReportFiles(dir, add)
}

// addEngineReportFiles prefers the LE shared engine volume (mounted into
// containerized steps on hosted/VM/local Docker). K8s has no /tmp/engine.
func addEngineReportFiles(envs map[string]string, addDir func(string)) {
	eng := sharedEngineVolPath(envs)
	if eng == "" {
		return
	}
	cleanEng := filepath.Clean(eng)
	// When both exec and stage IDs exist, only the composite scope is used —
	// never exec-only/build-only fallbacks that parallel stages would share
	// (and then delete after parse). Never glob harness/*/.
	for _, scope := range executionScopeCandidates(envs) {
		addDir(filepath.Join(cleanEng, "harness", scope))
	}
	// Legacy flat path (pre-scoped writers). Shared across executions, so only
	// consult it when this run itself has no execution/stage id.
	if executionScopeWithEnvs(envs) == "unknown" {
		addDir(cleanEng)
	}
}

func addWorkspaceReportFiles(workspace string, add, addDir func(string)) {
	if workspace == "" {
		return
	}
	addDir(filepath.Join(workspace, ".harness"))
	matches, err := zglob.Glob(filepath.Join(workspace, reportPathRegex))
	if err == nil {
		for _, match := range matches {
			if filepath.Base(match) == "go-cache-report.json" || hasUniqueReportFileName(match) {
				add(match)
			}
		}
	}
}

// envValue prefers step envs (Cloud VM parse path) then the LE process env
// (populated by setHarnessEnvs at setup).
func envValue(envs map[string]string, key string) string {
	if envs != nil {
		if value := strings.TrimSpace(envs[key]); value != "" {
			return value
		}
	}
	return strings.TrimSpace(os.Getenv(key))
}

func isolateSharedTmp(tmpPath string) string {
	return isolateSharedTmpWithEnvs(tmpPath, nil)
}

func isolateSharedTmpWithEnvs(tmpPath string, envs map[string]string) string {
	clean := filepath.Clean(tmpPath)
	if !isHostSharedTmp(clean) {
		return clean
	}
	return filepath.Join(clean, "harness", executionScopeWithEnvs(envs))
}

func isHostSharedTmp(clean string) bool {
	switch clean {
	case "/tmp", "/var/tmp", `\tmp`, `C:\tmp`, `c:\tmp`:
		return true
	}
	return clean == filepath.Clean(os.TempDir())
}

// executionScopeWithEnvs is the primary writer/reader scope. When both plan
// execution id and stage id are set, combine them so parallel stages of one
// run do not share harness/<scope>/go-cache-report.json.
func executionScopeWithEnvs(envs map[string]string) string {
	cands := executionScopeCandidates(envs)
	if len(cands) == 0 {
		return "unknown"
	}
	return cands[0]
}

// executionScopeCandidates returns the scopes to search for Go savings reports.
// When both plan execution id and stage id are set, only the composite
// exec_stage scope is returned — falling back to exec-only / build-only would
// let parallel stages of one run parse and delete each other's reports.
func executionScopeCandidates(envs map[string]string) []string {
	execID := sanitizePathElement(envValue(envs, "HARNESS_EXECUTION_ID"))
	stageID := sanitizePathElement(envValue(envs, "HARNESS_STAGE_ID"))
	buildID := sanitizePathElement(envValue(envs, "HARNESS_BUILD_ID"))
	if execID != "" && stageID != "" {
		return []string{execID + "_" + stageID}
	}
	var out []string
	seen := map[string]struct{}{}
	add := func(s string) {
		if s == "" {
			return
		}
		if _, ok := seen[s]; ok {
			return
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	add(execID)
	add(stageID)
	add(buildID)
	if len(out) == 0 {
		return []string{"unknown"}
	}
	return out
}

func sanitizePathElement(value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return ""
	}
	replacer := strings.NewReplacer("/", "_", `\`, "_", "..", "_")
	return replacer.Replace(value)
}

func parseReportFile(path string) (*golangTypes.Report, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var report golangTypes.Report
	if err := json.Unmarshal(data, &report); err != nil {
		return nil, err
	}
	if report.Version == 0 {
		report.Version = 1
	}
	return &report, nil
}

// GetMetadataFromGoMetrics returns total get ops and hits for telemetry.
func GetMetadataFromGoMetrics(metrics *types.SavingsRequest) (totalGets, hits int) {
	if metrics == nil {
		return 0, 0
	}
	for _, report := range metrics.GoMetrics.Reports {
		totalGets += int(report.Gets)
		hits += int(report.Hits)
	}
	return totalGets, hits
}
