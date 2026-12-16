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

const reportPathRegex = "**/.harness/go-cache-report.json"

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

	processed := 0
	for _, file := range files {
		report, err := parseReportFile(file)
		if err != nil {
			log.WithError(err).WithField("file", file).Errorln("failed to parse go cache report")
			continue
		}
		reports = append(reports, *report)
		totalDurationMs += int(report.DurationMs)
		if report.Hits > 0 {
			cacheState = types.OPTIMIZED
		} else if report.Gets > 0 || report.Puts > 0 {
			if cacheState != types.OPTIMIZED {
				cacheState = types.FULL_RUN
			}
		}
		if err := os.Remove(file); err != nil && !os.IsNotExist(err) {
			log.WithError(err).Warnf("failed to remove parsed Go cache report %s", file)
		}
		processed++
	}
	if processed == 0 {
		return types.DISABLED, nil, 0, fmt.Errorf("no go cache reports found")
	}
	return cacheState, reports, totalDurationMs, nil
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
	scope := executionScopeWithEnvs(envs)
	for _, cand := range candidates {
		if fi, err := os.Stat(cand); err == nil && fi.IsDir() {
			report := filepath.Join(cand, "harness", scope, "go-cache-report.json")
			if _, err := os.Stat(report); err == nil {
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

	if explicit := envValue(envs, "HARNESS_GO_CACHE_REPORT_PATH"); explicit != "" {
		add(explicit)
	}
	// Prefer the LE shared engine volume (mounted into containerized steps on
	// hosted/VM/local Docker). Writers nest under harness/<scope>/. When both
	// exec and stage IDs exist, only the composite scope is used — never
	// exec-only/build-only fallbacks that parallel stages would share (and
	// then delete after parse). Never glob harness/*/. K8s has no /tmp/engine.
	if eng := sharedEngineVolPath(envs); eng != "" {
		cleanEng := filepath.Clean(eng)
		for _, scope := range executionScopeCandidates(envs) {
			add(filepath.Join(cleanEng, "harness", scope, "go-cache-report.json"))
		}
		// Legacy flat path (pre-scoped writers). Shared across executions, so
		// only consult it when this run itself has no execution/stage id.
		if executionScopeWithEnvs(envs) == "unknown" {
			add(filepath.Join(cleanEng, "go-cache-report.json"))
		}
	}
	if tmpPath := envValue(envs, "HARNESS_TMP_PATH"); tmpPath != "" {
		isolated := isolateSharedTmpWithEnvs(tmpPath, envs)
		isolatedReport := filepath.Join(isolated, "go-cache-report.json")
		add(isolatedReport)
		if isolated != filepath.Clean(tmpPath) {
			_ = os.Remove(filepath.Join(filepath.Clean(tmpPath), "go-cache-report.json"))
			_ = os.Remove(filepath.Join(filepath.Clean(tmpPath), "harness-go-cache-report.json"))
		}
	}
	if workspace != "" {
		add(filepath.Join(workspace, ".harness", "go-cache-report.json"))
		matches, err := zglob.Glob(filepath.Join(workspace, reportPathRegex))
		if err == nil {
			for _, m := range matches {
				add(m)
			}
		}
	}
	if workdir := envValue(envs, "HARNESS_WORKDIR"); workdir != "" {
		add(filepath.Join(workdir, ".harness", "go-cache-report.json"))
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		add(filepath.Join(home, ".harness", "go-cache-report.json"))
	}
	return candidates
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
