// Copyright 2024 Drone.IO Inc. All rights reserved.
// Use of this source code is governed by the Polyform License
// that can be found in the LICENSE file.

//nolint:gocritic,gocyclo,funlen
package runtime

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	goRuntime "runtime"
	"strings"
	"time"

	"github.com/drone/runner-go/pipeline/runtime"
	"github.com/harness/lite-engine/api"
	"github.com/harness/lite-engine/common"
	"github.com/harness/lite-engine/engine"
	"github.com/harness/lite-engine/internal/filesystem"
	"github.com/harness/lite-engine/pipeline"
	"github.com/harness/lite-engine/ti/callgraph"
	tiCfg "github.com/harness/lite-engine/ti/config"
	"github.com/harness/lite-engine/ti/instrumentation"
	tiCommon "github.com/harness/lite-engine/ti/instrumentation/common"
	"github.com/harness/lite-engine/ti/instrumentation/csharp"
	"github.com/harness/lite-engine/ti/instrumentation/java"
	"github.com/harness/lite-engine/ti/instrumentation/python"
	"github.com/harness/lite-engine/ti/instrumentation/ruby"
	"github.com/harness/lite-engine/ti/quarantine"
	"github.com/harness/lite-engine/ti/report"
	"github.com/harness/lite-engine/ti/savings"
	filter "github.com/harness/lite-engine/ti/testsfilteration"
	tiClientTypes "github.com/harness/ti-client/chrysalis/types"
	telemetryutils "github.com/harness/ti-client/clientUtils/telemetryUtils"
	"github.com/harness/ti-client/types"
	"github.com/sirupsen/logrus"

	tiClient "github.com/harness/ti-client/client"
)

const (
	outDir                  = "%s/ti/v2/callgraph/cg/" // path passed as outDir in the config.ini file
	javaAgentV2Arg          = "-javaagent:%s=%s"
	javaAgentV2Jar          = "java-agent.jar"
	javaAgentV2Path         = "/java/v2/"
	filterV2Dir             = "%s/ti/v2/filter"
	configV2Dir             = "%s/ti/v2/java/config"
	waitTimeoutInSec        = 30
	agentV2LinkLength       = 3
	dotNetAgentLinkIndex    = 3
	dotNetAgentProfilerGUID = "{86A1D712-8FAE-4ECD-9333-DB03F62E44FA}"
	dotNetAgentV2LibLinux   = "net-agent.so"
	dotNetAgentV2LibWin     = "net-agent.dll"
	dotNetAgentV2Zip        = "dotnet-agent.zip"
	dotNetAgentV2Path       = "/dotnet/v2/"
	dotNetConfigV2Dir       = "%s/ti/v2/dotnet/config"
	javascriptRequireFile   = "ti-agent.cjs"
	nativeJavaAgentV2Name   = "java-agent-trampoline.jar"
	pythonAgentScript       = "harness_ti_plugin"
)

//nolint:gocritic,gocyclo,funlen
func executeRunTestsV2Step(ctx context.Context, f RunFunc, r *api.StartStepRequest, out io.Writer,
	tiConfig *tiCfg.Cfg) (*runtime.State, map[string]string, map[string]string, []byte, []*api.OutputV2, *types.TelemetryData, string, error) {
	start := time.Now()
	log := logrus.New()
	log.Out = out
	optimizationState := types.DISABLED
	step := toStep(r)
	setTiEnvVariables(step, tiConfig)
	step.Entrypoint = r.RunTestsV2.Entrypoint
	telemetryData := &types.TelemetryData{}
	coverageMarker := setCoverageTelemetryEnv(step)

	preCmd, selectedCountsFromReports, err := setupRunTestV2(
		ctx, &r.RunTestsV2, step.Name, r.WorkingDir, step.ID, log, step.Envs, tiConfig,
		&telemetryData.TestIntelligenceMetaData,
	)
	if err != nil {
		return nil, nil, nil, nil, nil, nil, string(optimizationState), err
	}
	command := r.RunTestsV2.Command[0]
	if preCmd != "" {
		command = fmt.Sprintf("%s\n%s", preCmd, command)
	}
	step.Command = []string{command}

	exportEnvFile := fmt.Sprintf("%s/%s-export.env", pipeline.GetSharedVolPath(), step.ID)
	step.Envs["DRONE_ENV"] = exportEnvFile

	// Set annotations file path for producers to write rich annotations JSON
	annotationsFile := fmt.Sprintf("%s/%s-annotations.json", pipeline.GetSharedVolPath(), step.ID)
	annotationsFileForEnv := engine.PathConverter(annotationsFile)
	step.Envs["HARNESS_ANNOTATIONS_FILE"] = annotationsFileForEnv

	// Set native artifact file path for hcli artifact uploads
	nativeArtifactFile := fmt.Sprintf("%s/%s-artifact.json", pipeline.GetSharedVolPath(), step.ID)
	step.Envs["HARNESS_ARTIFACT_FILE_PATH"] = engine.PathConverter(nativeArtifactFile)

	// For Windows containers, add the CLI directory to PATH
	injectCLIPathForWindowsContainer(step)

	if (len(r.OutputVars) > 0 || len(r.Outputs) > 0) && (len(step.Entrypoint) == 0 || len(step.Command) == 0) {
		return nil, nil, nil, nil, nil, nil, string(optimizationState), fmt.Errorf("output variable should not be set for unset entrypoint or command")
	}

	outputFile := fmt.Sprintf("%s/%s-output.env", pipeline.GetSharedVolPath(), step.ID)
	step.Envs["DRONE_OUTPUT"] = outputFile

	useCINewGodotEnvVersion := false
	if val, ok := step.Envs[ciNewVersionGodotEnv]; ok && val == trueValue {
		useCINewGodotEnvVersion = true
	}

	appendOutputCaptureCmd(step, r.Outputs, r.OutputVars, outputFile, useCINewGodotEnvVersion)

	artifactFile := fmt.Sprintf("%s/%s-artifact", pipeline.GetSharedVolPath(), step.ID)
	step.Envs["PLUGIN_ARTIFACT_FILE"] = artifactFile

	if metadataFile, found := step.Envs["PLUGIN_METADATA_FILE"]; found {
		step.Envs["PLUGIN_METADATA_FILE"] = fmt.Sprintf("%s/%s-%s", pipeline.GetSharedVolPath(), step.ID, metadataFile)
	}

	exited, err := f(ctx, step, out, r.LogDrone, false)
	timeTakenMs := time.Since(start).Milliseconds()

	var tests []*types.TestCase
	if r.RunTestsV2.IntelligenceMode {
		var collectionErr error
		tests, collectionErr = collectTestReportsAndCg(ctx, log, r, start, step.Name, tiConfig, telemetryData, step.Envs)
		if err == nil {
			err = collectionErr
		}
	} else {
		var collectReportsErr error
		tests, collectReportsErr = collectTestReports(ctx, log, r, step.Name, tiConfig, telemetryData)
		if err == nil {
			err = collectReportsErr
		}
	}

	// CI-22586: after reports populate totals, use them as selected counts only for
	// paths that explicitly run all tests or derive selection from executed reports.
	// A zero returned by test selection remains a legitimate zero.
	backfillRunTestsV2SelectedTelemetry(telemetryData, selectedCountsFromReports)

	// Check if all failed tests are quarantined and update exit code accordingly
	if exited != nil {
		exited.ExitCode, err = quarantine.CheckAndUpdateExitCodeForQuarantinedTests(ctx, tests, tiConfig, log, exited.ExitCode, err)
	}

	optimizationState = savings.ParseAndUploadSavings(ctx, r.WorkingDir, log, step.Name, checkStepSuccess(exited, err), timeTakenMs, tiConfig, step.Envs, telemetryData, common.StepTypeRunTestsV2)
	fillCoverageTelemetry(coverageMarker, telemetryData)

	exportEnvs, _ := fetchExportedVarsFromEnvFile(exportEnvFile, out, useCINewGodotEnvVersion)
	artifact, _ := fetchArtifactDataFromArtifactFile(artifactFile, out)

	summaryOutputs := make(map[string]string)
	reportSaveErr := report.SaveReportSummaryToOutputs(tests, summaryOutputs, r.Envs)
	if reportSaveErr != nil {
		log.Errorf("Error while saving report summary to outputs %s", reportSaveErr.Error())
	}
	summaryOutputsV2 := report.GetSummaryOutputsV2(summaryOutputs, r.Envs)
	if exited != nil && exited.Exited && exited.ExitCode == 0 {
		outputs, err := fetchExportedVarsFromEnvFile(outputFile, out, useCINewGodotEnvVersion) //nolint:govet
		if report.TestSummaryAsOutputEnabled(r.Envs) {
			if outputs == nil {
				outputs = make(map[string]string)
			}

			for k, v := range summaryOutputs {
				if _, ok := outputs[k]; !ok {
					outputs[k] = v
				}
			}
		}
		if len(r.Outputs) > 0 {
			outputsV2 := []*api.OutputV2{}
			for _, output := range r.Outputs {
				if _, ok := outputs[output.Key]; ok {
					outputsV2 = append(outputsV2, &api.OutputV2{
						Key:   output.Key,
						Value: outputs[output.Key],
						Type:  output.Type,
					})
				}
			}
			if report.TestSummaryAsOutputEnabled(r.Envs) {
				outputsV2 = report.AppendWithoutDuplicates(outputsV2, summaryOutputsV2)
			}
			return exited, outputs, exportEnvs, artifact, outputsV2, telemetryData, string(optimizationState), err
		} else if len(r.OutputVars) > 0 {
			// only return err when output vars are expected
			if report.TestSummaryAsOutputEnabled(r.Envs) {
				return exited, summaryOutputs, exportEnvs, artifact, summaryOutputsV2, telemetryData, string(optimizationState), err
			}
			return exited, outputs, exportEnvs, artifact, nil, telemetryData, string(optimizationState), err
		}
		if len(summaryOutputsV2) != 0 && report.TestSummaryAsOutputEnabled(r.Envs) {
			return exited, outputs, exportEnvs, artifact, summaryOutputsV2, telemetryData, string(optimizationState), nil
		}
		return exited, outputs, exportEnvs, artifact, nil, telemetryData, string(optimizationState), nil
	}
	if len(summaryOutputsV2) != 0 && report.TestSummaryAsOutputEnabled(r.Envs) {
		return exited, summaryOutputs, exportEnvs, artifact, summaryOutputsV2, telemetryData, string(optimizationState), err
	}

	// clean up folders
	tmpFilePath := filepath.Join(tiConfig.GetDataDir(), instrumentation.GetUniqueHash(r.ID, tiConfig))
	fs := filesystem.New()
	_ = fs.Remove(tmpFilePath)

	return exited, nil, exportEnvs, artifact, nil, telemetryData, string(optimizationState), err
}

//nolint:gocyclo
func SetupRunTestV2(
	ctx context.Context,
	config *api.RunTestsV2Config,
	stepID, workspace string,
	uniqueStepID string,
	log *logrus.Logger,
	envs map[string]string,
	tiConfig *tiCfg.Cfg,
	testMetadata *types.TestIntelligenceMetaData,
) (string, error) {
	preCmd, _, err := setupRunTestV2(ctx, config, stepID, workspace, uniqueStepID, log, envs, tiConfig, testMetadata)
	return preCmd, err
}

func setupRunTestV2(
	ctx context.Context,
	config *api.RunTestsV2Config,
	stepID, workspace string,
	uniqueStepID string,
	log *logrus.Logger,
	envs map[string]string,
	tiConfig *tiCfg.Cfg,
	testMetadata *types.TestIntelligenceMetaData,
) (string, bool, error) {
	agentPaths := make(map[string]string)
	fs := filesystem.New()
	tmpFilePath := filepath.Join(tiConfig.GetDataDir(), instrumentation.GetUniqueHash(uniqueStepID, tiConfig))
	var preCmd, skipTestsFilePath, filterfilePath, failedTestsFilePath string
	// Intelligence-off and enhanced-TI select tests by what actually executes, so
	// report totals are the authoritative selected counts.
	selectedCountsFromReports := true

	if instrumentation.ShouldSkipAgentInfrastructure(config.IntelligenceMode, envs) {
		log.Infoln("Skipping agent download and attach: intelligence mode and parallelism are both disabled")
		return preCmd, selectedCountsFromReports, nil
	}

	// This variable should use to pick up the qa version of the agents - this will allow a staging like option for
	// the agents, and would also help in diagnosing issues when needed. The value we look for is specific not a
	// simple "true" to have something that is more unique and hard to guess.
	qaEnvValue, ok := envs["HARNESS_TI_QA_ENV"]
	useQAEnv := ok && qaEnvValue == "QA_ENV_ENABLED"

	links, err := instrumentation.GetV2AgentDownloadLinks(ctx, tiConfig, useQAEnv)
	if err != nil {
		return preCmd, selectedCountsFromReports, fmt.Errorf("failed to get AgentV2 URL from TI")
	}
	if len(links) < agentV2LinkLength {
		return preCmd, selectedCountsFromReports, fmt.Errorf("error: Could not get agent V2 links from TI")
	}
	client := tiConfig.GetClient()
	err = downloadJavaAgent(ctx, tmpFilePath, links[0].URL, fs, log, client)
	if err != nil {
		return preCmd, selectedCountsFromReports, fmt.Errorf("failed to download Java agent")
	}

	rubyArtifactDir, err := downloadRubyAgent(ctx, tmpFilePath, links[2].URL, fs, log, client)
	if err != nil || rubyArtifactDir == "" {
		return preCmd, selectedCountsFromReports, fmt.Errorf("failed to download Ruby agent")
	}
	agentPaths["ruby"] = rubyArtifactDir

	pythonArtifactDir, err := downloadPythonAgent(ctx, tmpFilePath, links[1].URL, fs, log, client)
	if err != nil {
		return preCmd, selectedCountsFromReports, fmt.Errorf("failed to download Python agent")
	}
	agentPaths["python"] = pythonArtifactDir

	if len(links) > dotNetAgentLinkIndex {
		var dotNetArtifactDir string
		dotNetArtifactDir, err = downloadDotNetAgent(ctx, tmpFilePath, links[dotNetAgentLinkIndex].URL, fs, log, client)
		if err == nil {
			agentPaths["dotnet"] = dotNetArtifactDir
		} else {
			log.Warningln(".net agent installation failed. Continuing without .net support.")
		}
	}
	isPsh := IsPowershell(config.Entrypoint)
	preCmd, filterfilePath, skipTestsFilePath, failedTestsFilePath, err = getPreCmd(workspace, tmpFilePath, fs, log, envs, agentPaths, isPsh, tiConfig)
	if err != nil || pythonArtifactDir == "" {
		return preCmd, selectedCountsFromReports, fmt.Errorf("failed to set config file or env variable to inject agent, %s", err)
	}

	if enhancedFFVal, ok := envs["CI_TI_V2_ENHANCED_FF"]; ok && enhancedFFVal == trueValue {
		err = createSkipAndFailedTestsFiles(ctx, fs, stepID, workspace, log, tiConfig, skipTestsFilePath, failedTestsFilePath, envs, config)
		if err != nil {
			return preCmd, selectedCountsFromReports, fmt.Errorf("error while creating skip tests file %s", err)
		}
	} else {
		selectedCountsFromReports, err = createSelectedTestFile(
			ctx, fs, stepID, workspace, log, tiConfig, tmpFilePath, envs,
			config, filterfilePath, testMetadata,
		)
		if err != nil {
			return preCmd, selectedCountsFromReports, fmt.Errorf("error while creating filter file %s", err)
		}
	}
	return preCmd, selectedCountsFromReports, nil
}

// extractTestFiles filters out internal sentinel markers (e.g. NonCodeChainPath)
// and returns only actual test file paths for user-facing log reporting.
func extractTestFiles(paths []string) []string {
	files := make([]string, 0, len(paths))
	for _, p := range paths {
		if p != "" && p != instrumentation.NonCodeChainPath {
			files = append(files, p)
		}
	}
	return files
}

//nolint:funlen
func distributeSkipTestsForParallelism(
	ctx context.Context,
	skipTests []string,
	config *api.RunTestsV2Config,
	stepID, workspace string,
	log *logrus.Logger,
	tiConfig *tiCfg.Cfg,
	envs map[string]string,
) ([]string, error) {
	splitIdx, splitTotal := instrumentation.GetSplitIdxAndTotalWithMatrix(envs)
	log.Infof("Starting test splitting across parallel steps (step %d/%d)", splitIdx+1, splitTotal)

	// STEP 1: Get all test files using simple glob search
	allTestFilePaths, err := tiCommon.SimpleAutoDetectTestFiles(workspace, config.TestGlobs)
	if err != nil {
		log.WithError(err).Warnf("Failed to auto-detect test files for parallelism, using original skip list")
		return skipTests, err
	}
	log.Infof("Auto-detected %d test file(s) for splitting matching globs %v", len(allTestFilePaths), config.TestGlobs)
	log.Debugf("Auto-detected test files: %v", allTestFilePaths)

	// STEP 2: Remove TI skip files from discovered files
	skipSet := make(map[string]bool)
	for _, skip := range skipTests {
		skipSet[skip] = true
	}

	remainingFiles := make([]string, 0)
	for _, file := range allTestFilePaths {
		if !skipSet[file] {
			remainingFiles = append(remainingFiles, file)
		}
	}

	if len(remainingFiles) == 0 {
		tiSkipFilesCount := len(extractTestFiles(skipTests))
		log.Infof("No remaining runnable tests after TI skips for parallel distribution (%d discovered, %d ti-skipped test file(s))",
			len(allTestFilePaths), tiSkipFilesCount)
		return skipTests, nil
	}
	log.Infof("Discovered %d runnable test file(s) to distribute across parallel steps", len(remainingFiles))
	log.Debugf("Discovered runnable test files: %v", remainingFiles)

	// STEP 3: Get file timing data for balanced splitting (with fallback to equal distribution)
	fileTimes := make(map[string]float64)

	// Try to get timing data from TI service
	log.Infof("Attempting to get test timing data from TI service for %d remaining files", len(remainingFiles))
	client := tiConfig.GetClient()
	req := types.GetTestTimesReq{
		IncludeFilename: true, // We want file-based timing for our file paths
	}

	log.Debugf("Calling GetTestTimes for step: %s", stepID)
	if res, err := client.GetTestTimes(ctx, stepID, &req, 0, false); err == nil {
		// Convert the timing data to our format
		for filename, timing := range res.FileTimeMap {
			fileTimes[filename] = float64(timing)
		}
		if len(res.FileTimeMap) > 0 {
			log.Infof("Retrieved timing data for %d file(s) from TI service", len(res.FileTimeMap))
			log.Debugf("Historical test timings map: %v", fileTimes)
		}
	} else {
		log.WithError(err).Warnf("Failed to get timing data from TI service, using default timing")
	}

	// Assign default timing for files without timing data (assume 0.1 seconds per test file)
	const defaultTestTime = 0.1
	for _, file := range remainingFiles {
		if _, exists := fileTimes[file]; !exists {
			fileTimes[file] = defaultTestTime
		}
	}

	// STEP 4: Create balanced buckets using timing data
	buckets := make([][]string, splitTotal)
	bucketTimes := make([]float64, splitTotal)

	// Sort files by timing (largest first) for better distribution
	sortedFiles := make([]string, len(remainingFiles))
	copy(sortedFiles, remainingFiles)

	// Simple greedy bin-packing: assign each file to the bucket with least total time
	for _, file := range sortedFiles {
		fileTime := fileTimes[file]

		// Find bucket with minimum total time
		minBucket := 0
		minTime := bucketTimes[0]
		for i := 1; i < splitTotal; i++ {
			if bucketTimes[i] < minTime {
				minTime = bucketTimes[i]
				minBucket = i
			}
		}

		// Assign file to the bucket with least time
		buckets[minBucket] = append(buckets[minBucket], file)
		bucketTimes[minBucket] += fileTime
	}

	// Log bucket distribution at INFO level so it is visible in pipeline execution logs
	for i, bucket := range buckets {
		log.Infof("Parallel step %d/%d bucket allocation: %d test file(s)", i+1, splitTotal, len(bucket))
		log.Debugf("Parallel step %d/%d assigned test file(s) (estimated %.2fs): %v", i+1, splitTotal, bucketTimes[i], bucket)
	}

	// STEP 5: Create skip file = (original skip list + all buckets except current one)
	newSkipTests := make([]string, 0)

	// Add original TI skip recommendations
	newSkipTests = append(newSkipTests, skipTests...)

	// Add all buckets except the current step's bucket to skip list
	for i, bucket := range buckets {
		if i != splitIdx {
			newSkipTests = append(newSkipTests, bucket...)
		}
	}

	currentBucketSize := 0
	var currentAssignedTests []string
	if splitIdx < len(buckets) {
		currentBucketSize = len(buckets[splitIdx])
		currentAssignedTests = buckets[splitIdx]
	}

	newSkipFilesCount := len(extractTestFiles(newSkipTests))
	log.Infof("Parallel test splitting complete for step %d/%d: running %d test file(s), skipping %d test file(s)",
		splitIdx+1, splitTotal, currentBucketSize, newSkipFilesCount)
	log.Debugf("Step %d/%d test file(s) to run: %v, test file(s) to skip: %v",
		splitIdx+1, splitTotal, currentAssignedTests, extractTestFiles(newSkipTests))

	return newSkipTests, nil
}

// getPRChangedFilesForSkip returns the paths of files (still present after the PR) that must always re-run their
// dependent tests. It only applies to PR executions. runAllTests is true when it is a PR but the changed files
// could not be determined (or there are none), in which case all the tests must run, same as v1.
func getPRChangedFilesForSkip(ctx context.Context, workspace string, log *logrus.Logger, tiConfig *tiCfg.Cfg) (paths []string, runAllTests bool) {
	if instrumentation.IsManualExecution(tiConfig) || instrumentation.IsPushTriggerExecution(tiConfig) {
		return nil, false
	}
	files, err := instrumentation.GetChangedFilesPR(ctx, workspace, log)
	if err != nil || len(files) == 0 {
		log.WithError(err).Errorln("Unable to get changed files list for PR. Running all the tests.")
		return nil, true
	}
	log.Infof("Re-running tests depending on %d file(s) changed in the PR", len(files))
	return getPRChangedFilePaths(files), false
}

// getPRChangedFilePaths returns the paths of files that still exist after the PR (added/modified).
// Deleted files are dropped as they have no checksum. Renames are already split into deleted + added.
func getPRChangedFilePaths(files []types.File) []string {
	paths := make([]string, 0, len(files))
	for _, f := range files {
		if f.Status == types.FileDeleted || f.Name == "" {
			continue
		}
		paths = append(paths, f.Name)
	}
	return paths
}

func createSkipAndFailedTestsFiles(ctx context.Context, fs filesystem.FileSystem, stepID, workspace string,
	log *logrus.Logger, tiConfig *tiCfg.Cfg, skipTestsFilePath, failedTestsFilePath string, envs map[string]string, config *api.RunTestsV2Config) error {
	log.Debugf("Creating skip tests file at path: %s", skipTestsFilePath)

	// Ensure the directory exists before creating the file - use the same approach as createSelectedTestFile
	skipTestsFileDir := filepath.Dir(skipTestsFilePath)
	log.Debugf("Extracted directory path: %s", skipTestsFileDir)

	// Check if directory already exists
	var err error
	if _, err = os.Stat(skipTestsFileDir); os.IsNotExist(err) {
		log.Debugf("Directory does not exist, creating: %s", skipTestsFileDir)
	} else {
		log.Debugf("Directory already exists: %s", skipTestsFileDir)
	}

	err = fs.MkdirAll(skipTestsFileDir, os.ModePerm)
	if err != nil {
		log.WithError(err).Errorf("MkdirAll failed for directory %s", skipTestsFileDir)
		return fmt.Errorf("failed to create skip tests directory: %w", err)
	}

	// Verify directory was created successfully
	if _, err = os.Stat(skipTestsFileDir); os.IsNotExist(err) {
		log.Errorf("Directory still does not exist after MkdirAll: %s", skipTestsFileDir)
		return fmt.Errorf("directory creation verification failed: %s", skipTestsFileDir)
	}

	log.Debugf("Successfully created/verified directory: %s", skipTestsFileDir)

	if instrumentation.ShouldSkipAgentInfrastructure(config.IntelligenceMode, envs) {
		return nil
	}

	var skipTests, failedTests []string
	if config.IntelligenceMode {
		if instrumentation.IsParallelismActive(envs) {
			log.Infoln("Starting skip file and test splitting generation for TI enhanced mode")
		} else {
			log.Infoln("Starting skip file generation for TI enhanced mode")
		}

		// For PR executions, files changed in the PR (v1 style detection) get a virtual fixed checksum so that
		// every test depending on them is re-run. Uploads always use the real checksums.
		prChangedFiles, runAllTests := getPRChangedFilesForSkip(ctx, workspace, log, tiConfig)
		var err error
		if !runAllTests {
			// Get file checksums from git repository using workspace
			var fileChecksums map[string]uint64
			fileChecksums, _, err = instrumentation.GetGitFileChecksumsWithChangedFiles(ctx, workspace, log, prChangedFiles)
			if err == nil {
				log.Infof("Sending %d git file checksums from %s to ti-service for skip analysis", len(fileChecksums), workspace)
				skipTests, failedTests, err = sendFileChecksumsToTI(ctx, stepID, workspace, log, tiConfig, fileChecksums, envs)
			}
		}

		skipFilesCount := len(extractTestFiles(skipTests))
		failedFilesCount := len(extractTestFiles(failedTests))
		switch {
		case runAllTests:
			skipTests = []string{}
			failedTests = []string{}
		case err != nil:
			// Do not fail the step on a Test Intelligence error: fall back to a full run
			// (empty skip and failed lists), consistent with the legacy filter-file path.
			log.WithError(err).Errorln("Unable to get skip recommendations from Test Intelligence. Running all the tests.")
			skipTests = []string{}
			failedTests = []string{}
		case skipFilesCount == 0 && failedFilesCount == 0:
			log.Infoln("Test Intelligence determined to run all tests (no test files recommended to skip)")
		default:
			log.Infof("Test Intelligence skip recommendations received: %d test file(s) to skip, %d failed test file(s)",
				skipFilesCount, failedFilesCount)
			log.Debugf("Test Intelligence test files to skip: %v, failed test files: %v", extractTestFiles(skipTests), extractTestFiles(failedTests))
		}
	} else if instrumentation.IsParallelismActive(envs) {
		log.Infoln("Starting test splitting generation for parallelism (intelligence mode is off)")
		skipTests = []string{}
		failedTests = []string{}
	}

	if instrumentation.IsParallelismActive(envs) {
		newSkipTests, err := distributeSkipTestsForParallelism(
			ctx, skipTests, config, stepID, workspace, log, tiConfig, envs)
		if err != nil {
			log.WithError(err).Warnf("Failed to distribute skip tests for parallelism, using original skip list")
		} else {
			skipTests = newSkipTests
		}
	} else if instrumentation.IsMatrixEnabledStage(envs) && !instrumentation.IsStepParallelismEnabled(envs) {
		log.Infoln("Stage matrix without step parallelism detected; skipping step-level test distribution")
	}

	// Write skipTests to a text file on disk
	if err := writeSkipTestsToFile(fs, skipTests, skipTestsFilePath, log); err != nil {
		return fmt.Errorf("failed to write skip tests file: %w", err)
	}
	skipFilesCount := len(extractTestFiles(skipTests))
	log.Infof("Successfully generated skip file (%d test file(s) to skip)", skipFilesCount)
	log.Debugf("Successfully wrote skip tests file (%s, count=%d test file(s))", skipTestsFilePath, skipFilesCount)

	// Write failedTests to a text file on disk
	if err := writeFailedTestsToFile(fs, failedTests, failedTestsFilePath, log); err != nil {
		return fmt.Errorf("failed to write failed tests file: %w", err)
	}
	failedFilesCount := len(extractTestFiles(failedTests))
	if failedFilesCount > 0 {
		log.Infof("Successfully generated failed tests file (%d test file(s) to rerun)", failedFilesCount)
	}
	log.Debugf("Successfully wrote failed tests file (%s, count=%d test file(s))", failedTestsFilePath, failedFilesCount)

	return nil
}

func writeFailedTestsToFile(fs filesystem.FileSystem, failedTests []string, failedTestsFilePath string, log *logrus.Logger) error {
	return writeResultToFile(fs, failedTests, failedTestsFilePath, "failed tests", log)
}

// writeSkipTestsToFile writes the list of skip tests to a text file on disk
// Each test is written on a separate line. Creates an empty file if no tests to skip.
func writeSkipTestsToFile(fs filesystem.FileSystem, skipTests []string, skipTestsFilePath string, log *logrus.Logger) error {
	return writeResultToFile(fs, skipTests, skipTestsFilePath, "skip tests", log)
}

func writeResultToFile(fs filesystem.FileSystem, results []string, resultFilePath, category string, log *logrus.Logger) error {
	if len(results) > 0 {
		// Create the content with each test on a new line
		content := strings.Join(results, "\n") + "\n"

		// Create and write to file
		file, err := fs.Create(resultFilePath)
		if err != nil {
			log.WithError(err).Errorf("Failed to create %s file at %s", category, resultFilePath)
			return fmt.Errorf("failed to create %s file: %w", category, err)
		}
		defer file.Close()

		if _, err := file.WriteString(content); err != nil {
			log.WithError(err).Errorf("Failed to write %s to file %s", category, resultFilePath)
			return fmt.Errorf("failed to write %s to file: %w", category, err)
		}

		log.Debugf("Successfully wrote %d %s to file: %s", len(results), category, resultFilePath)
	} else {
		// Create empty file to indicate no tests to skip
		file, err := fs.Create(resultFilePath)
		if err != nil {
			log.WithError(err).Errorf("Failed to create empty %s file at %s", category, resultFilePath)
			return fmt.Errorf("failed to create empty %s file: %w", category, err)
		}
		file.Close()

		log.Debugf("Created empty %s file (no results): %s", category, resultFilePath)
	}

	return nil
}

// sendFileChecksumsToTI gets git file checksums from the specified repository
// and sends them to ti-service to get skip recommendations for test intelligence
func sendFileChecksumsToTI(ctx context.Context, stepID, workspace string,
	log *logrus.Logger, tiConfig *tiCfg.Cfg, fileChecksums map[string]uint64, envs map[string]string) (skipTests, failedTests []string, err error) {
	startTime := time.Now()
	log.Infof("Starting TI service request to get skip recommendations for step %s", stepID)

	if len(fileChecksums) == 0 {
		log.Warnf("No files found in git repository: %s", workspace)
		return nil, nil, nil
	}

	// Get ti-service client
	c := tiConfig.GetClient()

	log.Debugf("fileChecksums: %s", fmt.Sprintf("%#v", fileChecksums))
	log.Infof("Sending %d file checksums to ti-service for skip analysis", len(fileChecksums))

	// Call tiClient.GetSkipTests method to get files to skip
	skipTestRequest := tiClientTypes.SkipTestsRequest{
		Files:            fileChecksums,
		ExecutionContext: map[string]string{},
	}
	executionContext := instrumentation.GetTIExecutionContext(envs)
	if executionContext != nil {
		skipTestRequest.ExecutionContext = executionContext
	}
	skipResponse, err := c.GetSkipTests(ctx, skipTestRequest)
	if err != nil {
		err = fmt.Errorf("failed to get skip recommendations from ti-service: %w", err)
		return nil, nil, err
	}

	// Check if NonCodeChainPath is in the skip list
	found := false
	for _, skipTest := range skipResponse.SkipTests {
		if skipTest == instrumentation.NonCodeChainPath {
			found = true
			break
		}
	}

	// If NonCodeChainPath is not found in skip list, return empty skip list and faild tests - Run all tests
	if !found && len(skipResponse.SkipTests) != 0 {
		log.Infof("A non code file has changed, running all tests")
		skipTests = []string{}
		failedTests = []string{}
		return skipTests, failedTests, nil
	}

	log.Infof("Completed TI service request for skip recommendations for step %s, took %.2f seconds",
		stepID, time.Since(startTime).Seconds())

	skipTests = skipResponse.SkipTests
	failedTests = skipResponse.FailedTests
	return skipTests, failedTests, nil
}

// Second parameter in return type (bool) is will be used to decide whether the filter file should be created or not.
// In case of running all the cases no filter file should be created.
func getTestsSelection(ctx context.Context, fs filesystem.FileSystem, stepID, workspace string, log *logrus.Logger,
	isManual bool, tiConfig *tiCfg.Cfg, envs map[string]string, runV2Config *api.RunTestsV2Config) (types.SelectTestsResp, bool) {
	selection := types.SelectTestsResp{}
	runOnlySelectedTests := false
	testGlobs := sanitizeTestGlobsV2(runV2Config.TestGlobs)

	if runV2Config.IntelligenceMode {
		if isManual {
			log.Infoln("Cannot find Git Information - Running all tests\nIf this is unexpected, ensure git connector is configured to have API access")
			runOnlySelectedTests = false
		} else {
			selection, runOnlySelectedTests = getTestsSelectionWithTiModeEnabled(ctx, fs, stepID, workspace, log, isManual, tiConfig, envs, runV2Config, testGlobs)
		}
	}

	// Test splitting: only when parallelism is enabled (excludes stage matrix without step parallelism)
	if instrumentation.IsParallelismActive(envs) {
		log.Debugln("Parallelism is enabled!")
		runOnlySelectedTests = instrumentation.ComputeSelectedTestsV2(ctx, runV2Config, log, &selection, stepID, workspace, envs, testGlobs, tiConfig, runOnlySelectedTests, fs)
	} else if instrumentation.IsMatrixEnabledStage(envs) && !instrumentation.IsStepParallelismEnabled(envs) {
		log.Infoln("Stage matrix without step parallelism detected; skipping test splitting")
	}

	return selection, runOnlySelectedTests
}

func getTestsSelectionWithTiModeEnabled(ctx context.Context, fs filesystem.FileSystem, stepID, workspace string, log *logrus.Logger,
	isManual bool, tiConfig *tiCfg.Cfg, envs map[string]string, runV2Config *api.RunTestsV2Config, testGlobs []string) (types.SelectTestsResp, bool) { //nolint:unparam
	selection := types.SelectTestsResp{}
	// Question : Here i can see feature state is being defined in Runtest but here we don't have runOnlySelected tests so should we always defined as optimized state
	var files []types.File
	var err error
	runOnlySelectedTests := true
	if instrumentation.IsPushTriggerExecution(tiConfig) {
		lastSuccessfulCommitID, commitErr := instrumentation.GetCommitInfo(ctx, stepID, tiConfig)
		if commitErr != nil {
			log.Infoln("Failed to get reference commit", "error", commitErr)
			return selection, false // TI selected all the tests to be run
		}

		if lastSuccessfulCommitID != "" {
			log.Infoln("Using reference commit: ", lastSuccessfulCommitID)
			files, err = instrumentation.GetChangedFilesPush(ctx, workspace, lastSuccessfulCommitID, tiConfig.GetSha(), log)
			if err != nil {
				log.Errorln("Unable to get changed files list. Running all the tests.", "error", err)
				return selection, false
			}
		} else {
			log.Infoln("No reference commit found")
			runOnlySelectedTests = false
		}
	} else {
		files, err = instrumentation.GetChangedFilesPR(ctx, workspace, log)
		if err != nil || len(files) == 0 {
			log.Errorln("Unable to get changed files list for PR. Running all the tests.", "error", err)
			return selection, false // TI selected all the tests to be run
		}
	}

	filesWithpkg := java.ReadPkgs(log, fs, workspace, files)
	rerunFailedTests := instrumentation.IsRerunFailedTestsEnabled(envs) && instrumentation.IsPushTriggerExecution(tiConfig)
	selection, err = instrumentation.SelectTests(ctx, workspace, filesWithpkg, runOnlySelectedTests, stepID, testGlobs, fs, tiConfig, rerunFailedTests)
	if err != nil {
		log.WithError(err).Errorln("An unexpected error occurred during test selection. Running all tests.")
		runOnlySelectedTests = false
	} else if selection.SelectAll {
		log.Infoln("Test Intelligence determined to run all the tests")
		runOnlySelectedTests = false
	} else {
		log.Infof("Running %d test(s) selected by Test Intelligence", len(selection.Tests))
		log.Debugf("Tests selected by Test Intelligence: %s", selection.Tests)
		runOnlySelectedTests = true
	}
	return selection, runOnlySelectedTests
}

func createOutDir(tmpDir string, fs filesystem.FileSystem, log *logrus.Logger) (string, error) {
	outDir := fmt.Sprintf(outDir, tmpDir)
	err := fs.MkdirAll(outDir, os.ModePerm)
	if err != nil {
		log.WithError(err).Errorln(fmt.Sprintf("could not create nested Output directory %s", outDir))
		return "", err
	}
	return outDir, nil
}

func getFilterFilePath(tmpDir string, splitIdx int) string {
	filterFileDir := fmt.Sprintf(filterV2Dir, tmpDir)

	// filterfilePath will look like /tmp/engine/ti/v2/filter/filter_1...
	filterfilePath := fmt.Sprintf("%s/filter_%d", filterFileDir, splitIdx)

	return filterfilePath
}

func getSkipTestsFilePath(tmpDir string, splitIdx int) string {
	skipTestsFileDir := fmt.Sprintf(filterV2Dir, tmpDir)

	// skipTestsFilePath will look like /tmp/engine/ti/v2/skip/skip_1...
	skipTestsFilePath := fmt.Sprintf("%s/skip_tests_%d", skipTestsFileDir, splitIdx)

	return skipTestsFilePath
}

func getFailedTestsFilePath(tmpDir string, splitIdx int) string {
	failedTestsFileDir := fmt.Sprintf(filterV2Dir, tmpDir)

	// failedTestsFilePath will look like /tmp/engine/ti/v2/failed/failed_1...
	failedTestsFilePath := fmt.Sprintf("%s/failed_tests_%d", failedTestsFileDir, splitIdx)

	return failedTestsFilePath
}

func createJavaConfigFile(workspace, tmpDir string, fs filesystem.FileSystem, log *logrus.Logger, filterfilePath, skipTestsFilePath, outDir string, splitIdx int, envs map[string]string) (string, error) {
	iniFileDir := fmt.Sprintf(configV2Dir, tmpDir)
	err := fs.MkdirAll(iniFileDir, os.ModePerm)
	if err != nil {
		log.WithError(err).Errorln(fmt.Sprintf("could not create nested directory %s", iniFileDir))
		return "", err
	}
	// create file paths with splitidx for splitting
	iniFile := fmt.Sprintf("%s/config_%d.ini", iniFileDir, splitIdx)

	// The enhanced flow keys every callgraph node on its git-tracked file path. The agent only
	// emits those paths under sourceFilesNonNative, and ignoreMethodLevel keeps nodes at class
	// granularity so one node maps to one file. Without both, nodes carry only a
	// package/class/method identifier, which can never match a git checksum.
	enhancedOpts := ""
	if envs["CI_TI_V2_ENHANCED_FF"] == trueValue {
		enhancedOpts = `
	sourceFilesNonNative: true
	ignoreMethodLevel: true`
		// The agent resolves class -> git-relative file path by scanning source roots. Under
		// Bazel the test runs in a sandbox with no .git above the classpath and HARNESS_WORKSPACE
		// is stripped, so without an explicit workspace no root is found and file-path
		// entries in the skip file never match.
		if workspace != "" {
			enhancedOpts += fmt.Sprintf("\n\tworkspace: %s", workspace)
		}
	}

	// skipFile is written here as well as exported as TI_SKIP_FILE_PATH. Maven and Gradle
	// forked JVMs inherit the step environment, but Bazel runs each test with a clean
	// environment and forwards only what .bazelrc names (JAVA_TOOL_OPTIONS), so under Bazel
	// the agent never sees TI_SKIP_FILE_PATH. The config path rides in the -javaagent
	// argument, so it reaches the agent whatever the build tool.
	data := fmt.Sprintf(`outDir: %s
	logLevel: 0
	logConsole: false
	writeTo: JSON
	packageInference: true%s
	filterFile: %s
	skipFile: %s`, outDir, enhancedOpts, filterfilePath, skipTestsFilePath)

	log.Infof("Writing Java agent config file to %s", iniFile)
	log.Debugf("Java agent config (%s):\n%s", iniFile, data)
	f, err := fs.Create(iniFile)
	if err != nil {
		log.WithError(err).Errorln(fmt.Sprintf("could not create config file %s", iniFile))
		return "", err
	}

	_, err = f.WriteString(data)
	defer f.Close()
	if err != nil {
		log.WithError(err).Errorln(fmt.Sprintf("could not write %s to config file %s", data, iniFile))
		return "", err
	}

	return iniFile, nil // path of config.ini file
}

func createDotNetConfigFile(tmpDir string, fs filesystem.FileSystem, log *logrus.Logger, filterfilePath, outDir string, splitIdx int) (string, error) {
	jsonFileDir := fmt.Sprintf(dotNetConfigV2Dir, tmpDir)
	err := fs.MkdirAll(jsonFileDir, os.ModePerm)
	if err != nil {
		log.WithError(err).Errorln(fmt.Sprintf("could not create nested directory %s", jsonFileDir))
		return "", err
	}
	// create file paths with splitidx for splitting
	jsonFile := fmt.Sprintf("%s/config_%d.json", jsonFileDir, splitIdx)

	data := fmt.Sprintf(`{
		"logging":{
			"level": "information",
			"console": "false",
			"file": "%s/log"
		},
		"outdir": "%s",
		"filterFile": "%s"
	}`, outDir, outDir, filterfilePath)

	log.Infof("Writing .NET agent config file to %s", jsonFile)
	log.Debugf(".NET agent config (%s):\n%s", jsonFile, data)
	f, err := fs.Create(jsonFile)
	if err != nil {
		log.WithError(err).Errorln(fmt.Sprintf("could not create config file %s", jsonFile))
		return "", err
	}

	_, err = f.WriteString(data)
	defer f.Close()
	if err != nil {
		log.WithError(err).Errorln(fmt.Sprintf("could not write %s to config file %s", data, jsonFile))
		return "", err
	}

	return jsonFile, nil // path of config.json file
}

// Here we are setting up env var to invoke agant along with creating config file and .bazelrc file
//
//nolint:funlen,gocyclo,lll,unparam
func getPreCmd(workspace, tmpFilePath string, fs filesystem.FileSystem, log *logrus.Logger, envs, agentPaths map[string]string, isPsh bool, tiConfig *tiCfg.Cfg) (preCmd, filterFilePath, skipTestsFilePath, failedTestsFilePath string, err error) {
	splitIdx := 0
	if instrumentation.IsParallelismActive(envs) {
		log.Infoln("Initializing settings for test splitting and parallelism")
		splitIdx, _ = instrumentation.GetSplitIdxAndTotalWithMatrix(envs)
	}

	outDir, err := createOutDir(tmpFilePath, fs, log)
	if err != nil {
		log.WithError(err).Errorln("failed to create outDir")
		return "", "", "", "", err
	}

	filterFilePath = getFilterFilePath(tmpFilePath, splitIdx)
	skipTestsFilePath = getSkipTestsFilePath(tmpFilePath, splitIdx)
	failedTestsFilePath = getFailedTestsFilePath(tmpFilePath, splitIdx)

	envs["TI"] = "1"
	envs["TI_V2"] = "1"
	envs["TI_OUTPUT_PATH"] = outDir
	envs["TI_FILTER_FILE_PATH"] = filterFilePath
	envs["TI_SKIP_FILE_PATH"] = skipTestsFilePath
	envs["TI_FAILED_TESTS_FILE_PATH"] = failedTestsFilePath

	// Java
	iniFilePath, err := createJavaConfigFile(workspace, tmpFilePath, fs, log, filterFilePath, skipTestsFilePath, outDir, splitIdx, envs)
	if err != nil {
		log.WithError(err).Errorln(fmt.Sprintf("could not create java agent config file in path %s", iniFilePath))
		return "", "", "", "", err
	}

	err = writetoBazelrcFile(log, fs)
	if err != nil {
		log.WithError(err).Errorln("failed to write in .bazelrc file")
		return "", "", "", "", err
	}
	javaAgentPath := fmt.Sprintf("%s%s%s", tmpFilePath, javaAgentV2Path, javaAgentV2Jar)
	agentArg := fmt.Sprintf(javaAgentV2Arg, javaAgentPath, iniFilePath)
	envs["JAVA_TOOL_OPTIONS"] = agentArg

	repoPath, err := ruby.UnzipAndGetTestInfo(agentPaths["ruby"], log)
	if err != nil {
		log.WithError(err).Errorln("failed to unzip and get test info for the ruby agent")
		return "", "", "", "", err
	}

	repoPathPython, err := python.UnzipAndGetTestInfoV2(agentPaths["python"], log)
	if err != nil {
		return "", "", "", "", err
	}

	if agentPath, exists := agentPaths["dotnet"]; exists {
		err = csharp.Unzip(agentPath, log)
		if err != nil {
			return "", "", "", "", err
		}
	}

	// Use DEBUG to redirect error logs as needed
	if !isPsh {
		preCmd = fmt.Sprintf(`if [ "$(printf %%s "$DEBUG" | tr '[:upper:]' '[:lower:]')" != "true" ]; then redir="2>/dev/null"; else redir=""; fi;`)
	}

	if !isPsh {
		preCmd += fmt.Sprintf(`
if command -v bundle >/dev/null; then
  if [ "$redir" = "2>/dev/null" ]; then
    { bundle add rspec_junit_formatter 2>/dev/null && \
      bundle add harness_ruby_agent --path "%s" --version "%s" 2>/dev/null; } \
      || echo 'Error: Failed to add rspec_junit_formatter, harness_ruby_agent.'
  else
    { bundle add rspec_junit_formatter && \
      bundle add harness_ruby_agent --path "%s" --version "%s"; } \
      || echo 'Error: Failed to add rspec_junit_formatter, harness_ruby_agent.'
  fi
fi
`, repoPath, "0.0.1", repoPath, "0.0.1")
	} else {
		preCmd += fmt.Sprintf("\nif ($env:DEBUG -ieq 'true') { bundle add rspec_junit_formatter; bundle add harness_ruby_agent --path '%s' --version '%s' } else { try { bundle add rspec_junit_formatter 2>$null } catch { Write-Host 'Error: Failed to add rspec_junit_formatter.' }; try { bundle add harness_ruby_agent --path '%s' --version '%s' 2>$null } catch { Write-Host 'Error: Failed to add harness_ruby_agent.' } };", repoPath, "0.0.1", repoPath, "0.0.1")
	}

	disableJunitVarName := "TI_DISABLE_JUNIT_INSTRUMENTATION"
	disableJunitInstrumentation := false
	if _, ok := envs[disableJunitVarName]; ok {
		disableJunitInstrumentation = true
	}

	err = ruby.WriteRspecFile(workspace, repoPath, splitIdx, disableJunitInstrumentation)
	if err != nil {
		log.Errorln("Unable to write rspec-local file automatically", err)
		return "", "", "", "", err
	}

	// Python
	var whlFilePath string
	pyPluginFilePath, err := python.FindPyPluginFile(repoPathPython)

	if err != nil {
		whlFilePath, err = python.FindWhlFile(repoPathPython)
		if err != nil {
			return "", "", "", "", err
		}
	}

	disablePythonV2CodeModification := false
	if _, ok := envs["TI_DISABLE_PYTHON_CODE_MODIFICATIONS"]; ok {
		disablePythonV2CodeModification = true
	}

	if pyPluginFilePath != "" {
		// .py plugin present — skip wheel install
		log.Infof("Found .py plugin file. Setting PYTEST_PLUGINS and PYTHONPATH.")
		envs["PYTEST_PLUGINS"] = "harness_ti_pytest_plugin"
		envs["PYTHONPATH"] = filepath.Dir(pyPluginFilePath)

		// Run modifytox.py only if not disabled
		if !disablePythonV2CodeModification {
			modifyToxFileName := filepath.Join(repoPathPython, "modifytox.py")
			if !isPsh {
				preCmd += fmt.Sprintf("\npython3 %s %s || true;", modifyToxFileName, workspace)
			} else {
				preCmd += fmt.Sprintf("\ntry { python3 %s %s } catch { $null };", modifyToxFileName, workspace)
			}
		}
	} else {
		// .py plugin file not found — fall back to .whl install
		log.Warnln("No .py plugin file found. Falling back to .whl install.")

		if !isPsh {
			preCmd += fmt.Sprintf(`
if command -v python3 >/dev/null; then
  if [ "$redir" = "2>/dev/null" ]; then
    python3 -m pip install %s 2>/dev/null || echo 'Error: Failed to install Python agent.'
  else
    python3 -m pip install %s || echo 'Error: Failed to install Python agent.'
  fi
fi
`, whlFilePath, whlFilePath)
		} else {
			preCmd += fmt.Sprintf("\nif ($env:DEBUG -ieq 'true') { python3 -m pip install %s } else { try { python3 -m pip install %s 2>$null } catch { Write-Host 'Error: Failed to install Python agent.' } };", whlFilePath, whlFilePath)
		}

		// Run modifytox.py only if not disabled
		if !disablePythonV2CodeModification {
			modifyToxFileName := filepath.Join(repoPathPython, "modifytox.py")
			if !isPsh {
				preCmd += fmt.Sprintf("\npython3 %s %s %s || true;", modifyToxFileName, workspace, whlFilePath)
			} else {
				preCmd += fmt.Sprintf("\ntry { python3 %s %s %s } catch { $null };", modifyToxFileName, workspace, whlFilePath)
			}
		}
	}

	// .Net
	if _, exists := agentPaths["dotnet"]; exists {
		dotNetJSONFilePath, err := createDotNetConfigFile(tmpFilePath, fs, log, filterFilePath, outDir, splitIdx)
		if err != nil {
			log.WithError(err).Errorln(fmt.Sprintf("could not create dotnet agent config file in path %s", dotNetJSONFilePath))
			return "", "", "", "", err
		}

		dotNetAgentPath := fmt.Sprintf("%s%s%s", tmpFilePath, dotNetAgentV2Path, dotNetAgentV2LibLinux)
		envs["CORECLR_PROFILER_PATH"] = dotNetAgentPath

		if goRuntime.GOOS == "linux" {
			dotNetAgentPathLinux := fmt.Sprintf("%s%slinux/%s", tmpFilePath, dotNetAgentV2Path, dotNetAgentV2LibLinux)
			dotNetAgentPathAlpine := fmt.Sprintf("%s%salpine/%s", tmpFilePath, dotNetAgentV2Path, dotNetAgentV2LibLinux)

			envs["CORECLR_PROFILER_PATH_ALPINE"] = dotNetAgentPathAlpine
			envs["CORECLR_PROFILER_PATH_LINUX"] = dotNetAgentPathLinux
			envs["CORECLR_PROFILER_PATH"] = dotNetAgentPathLinux

			if !isPsh {
				preCmd += "\nif cat /etc/os-release | grep -iq alpine ; then export CORECLR_PROFILER_PATH=$CORECLR_PROFILER_PATH_ALPINE; fi;"
			} else {
				preCmd += "\nIf (Get-Content /etc/os-release | %{$_ -match 'alpine'}) { [System.Environment]::SetEnvironmentVariable('CORECLR_PROFILER_PATH', [System.Environment]::GetEnvironmentVariable('CORECLR_PROFILER_PATH_ALPINE')); }"
			}

			if jsFFVal, ok := envs["CI_ENABLE_RUNTESTV2_JS_FF"]; ok && jsFFVal == trueValue {
				jsAgentPathLinux := fmt.Sprintf("%s%slinux/%s", tmpFilePath, dotNetAgentV2Path, javascriptRequireFile)
				jsAgentPathAlpine := fmt.Sprintf("%s%salpine/%s", tmpFilePath, dotNetAgentV2Path, javascriptRequireFile)

				envs["NODE_OPTIONS"] = fmt.Sprintf("-r %s", jsAgentPathLinux)
				envs["NODE_OPTIONS_ALPINE"] = fmt.Sprintf("-r %s", jsAgentPathAlpine)
				envs["NODE_OPTIONS_LINUX"] = fmt.Sprintf("-r %s", jsAgentPathLinux)

				if !isPsh {
					preCmd += "\nif cat /etc/os-release | grep -iq alpine ; then export NODE_OPTIONS=$NODE_OPTIONS_ALPINE; fi;"
				} else {
					preCmd += "\nIf (Get-Content /etc/os-release | %{$_ -match 'alpine'}) { [System.Environment]::SetEnvironmentVariable('NODE_OPTIONS', [System.Environment]::GetEnvironmentVariable('NODE_OPTIONS_ALPINE')); }"
				}
			}

			if javaFFVal, ok := envs["CI_ENABLE_RUNTESTV2_JAVA_V2_FF"]; ok && javaFFVal == trueValue {
				javaAgentPathLinux := fmt.Sprintf("%s%slinux/%s", tmpFilePath, dotNetAgentV2Path, nativeJavaAgentV2Name)
				javaAgentPathAlpine := fmt.Sprintf("%s%salpine/%s", tmpFilePath, dotNetAgentV2Path, nativeJavaAgentV2Name)

				envs["JAVA_TOOL_OPTIONS"] = fmt.Sprintf("-javaagent:%s", javaAgentPathLinux)
				envs["JAVA_TOOL_OPTIONS_ALPINE"] = fmt.Sprintf("-javaagent:%s", javaAgentPathAlpine)
				envs["JAVA_TOOL_OPTIONS_LINUX"] = fmt.Sprintf("-javaagent:%s", javaAgentPathLinux)

				if !isPsh {
					preCmd += "\nif cat /etc/os-release | grep -iq alpine ; then export JAVA_TOOL_OPTIONS=$JAVA_TOOL_OPTIONS_ALPINE; fi;"
				} else {
					preCmd += "\nIf (Get-Content /etc/os-release | %{$_ -match 'alpine'}) { [System.Environment]::SetEnvironmentVariable('JAVA_TOOL_OPTIONS', [System.Environment]::GetEnvironmentVariable('JAVA_TOOL_OPTIONS_ALPINE')); }"
				}
			}

			if pythonFFVal, ok := envs["CI_ENABLE_RUNTESTV2_PYTHON_V2_FF"]; ok && pythonFFVal == trueValue {
				pythonAgentPathLinux := fmt.Sprintf("%s%slinux/%s", tmpFilePath, dotNetAgentV2Path, pythonAgentScript)
				pythonAgentPathAlpine := fmt.Sprintf("%s%salpine/%s", tmpFilePath, dotNetAgentV2Path, pythonAgentScript)

				envs["PYTEST_PLUGINS"] = pythonAgentScript

				envs["PYTHONPATH"] = filepath.Dir(pythonAgentPathLinux)
				envs["PYTHONPATH_ALPINE"] = filepath.Dir(pythonAgentPathAlpine)
				envs["PYTHONPATH_LINUX"] = filepath.Dir(pythonAgentPathLinux)

				if !isPsh {
					preCmd += "\nif cat /etc/os-release | grep -iq alpine ; then export PYTHONPATH=$PYTHONPATH_ALPINE; fi;"
				} else {
					preCmd += "\nIf (Get-Content /etc/os-release | %{$_ -match 'alpine'}) { [System.Environment]::SetEnvironmentVariable('PYTHONPATH', [System.Environment]::GetEnvironmentVariable('PYTHONPATH_ALPINE')); }"
				}
			}
		}

		if goRuntime.GOOS == windowsOS {
			dotNetAgentPathWindows := fmt.Sprintf("%s%spack/%s", tmpFilePath, dotNetAgentV2Path, dotNetAgentV2LibWin)
			envs["CORECLR_PROFILER_PATH"] = dotNetAgentPathWindows
			if jsFFVal, ok := envs["CI_ENABLE_RUNTESTV2_JS_FF"]; ok && jsFFVal == trueValue {
				jsAgentPathWindows := fmt.Sprintf("%s%spack/%s", tmpFilePath, dotNetAgentV2Path, javascriptRequireFile)
				envs["NODE_OPTIONS"] = fmt.Sprintf("-r %s", jsAgentPathWindows)
			}
		}
		envs["CORECLR_PROFILER"] = dotNetAgentProfilerGUID
		envs["CORECLR_ENABLE_PROFILING"] = "1"
		envs["TI_DOTNET_CONFIG"] = dotNetJSONFilePath
	}
	return preCmd, filterFilePath, skipTestsFilePath, failedTestsFilePath, nil
}

func downloadJavaAgent(ctx context.Context, path, javaAgentV2Url string, fs filesystem.FileSystem, log *logrus.Logger, client tiClient.Client) error {
	javaAgentPath := fmt.Sprintf("%s%s", javaAgentV2Path, javaAgentV2Jar)
	dir := filepath.Join(path, javaAgentPath)
	err := instrumentation.DownloadFile(ctx, dir, javaAgentV2Url, fs, client)
	if err != nil {
		log.WithError(err).Errorln("could not download java agent")
		return err
	}
	return nil
}

func downloadRubyAgent(ctx context.Context, path, rubyAgentV2Url string, fs filesystem.FileSystem, log *logrus.Logger, client tiClient.Client) (string, error) {
	dir := filepath.Join(path, "ruby", "ruby-agent.zip")
	installDir := filepath.Dir(dir)
	err := instrumentation.DownloadFile(ctx, dir, rubyAgentV2Url, fs, client)
	if err != nil {
		log.WithError(err).Errorln("could not download ruby agent")
		return "", err
	}
	return installDir, nil
}

func downloadPythonAgent(ctx context.Context, path, pythonAgentV2Url string, fs filesystem.FileSystem, log *logrus.Logger, client tiClient.Client) (string, error) {
	dir := filepath.Join(path, "python", "python-agent-v2.zip")
	installDir := filepath.Dir(dir)
	err := instrumentation.DownloadFile(ctx, dir, pythonAgentV2Url, fs, client)
	if err != nil {
		log.WithError(err).Errorln("could not download python agent")
		return "", err
	}
	return installDir, nil
}

func downloadDotNetAgent(ctx context.Context, path, dotNetAgentV2Url string, fs filesystem.FileSystem, log *logrus.Logger, client tiClient.Client) (string, error) {
	dotNetAgentPath := fmt.Sprintf("%s%s", dotNetAgentV2Path, dotNetAgentV2Zip)
	dir := filepath.Join(path, dotNetAgentPath)
	installDir := filepath.Dir(dir)
	err := instrumentation.DownloadFile(ctx, dir, dotNetAgentV2Url, fs, client)
	if err != nil {
		log.WithError(err).Errorln("could not download .net agent")
		return "", err
	}
	return installDir, nil
}

// This is nothing but filterfile where all the tests selected will be stored
func createSelectedTestFile(ctx context.Context, fs filesystem.FileSystem, stepID, workspace string, log *logrus.Logger,
	tiConfig *tiCfg.Cfg, tmpFilepath string, envs map[string]string, runV2Config *api.RunTestsV2Config, filterFilePath string, testMetadata *types.TestIntelligenceMetaData) (bool, error) {
	log.Infof("Starting filter file generation for legacy TI mode (filterFilePath: %s)", filterFilePath)
	isManualExecution := instrumentation.IsManualExecution(tiConfig)
	resp, isFilterFilePresent := getTestsSelection(ctx, fs, stepID, workspace, log, isManualExecution, tiConfig, envs, runV2Config)
	if runV2Config.IntelligenceMode {
		if isFilterFilePresent {
			// TI selected subset of tests
			tiConfig.WriteFeatureState(stepID, types.TI, types.OPTIMIZED)
		} else {
			// TI selected all tests or returned an error which resulted in full run
			tiConfig.WriteFeatureState(stepID, types.TI, types.FULL_RUN)
		}
	}

	filterFileDir := fmt.Sprintf(filterV2Dir, tmpFilepath)

	err := fs.MkdirAll(filterFileDir, os.ModePerm)
	if err != nil {
		log.WithError(err).Errorln(fmt.Sprintf("could not create nested directory %s", filterFileDir))
		return !isFilterFilePresent, err
	}
	err = filter.PopulateItemInFilterFile(resp, filterFilePath, fs, isFilterFilePresent)

	if err != nil {
		log.WithError(err).Errorln("failed to populate items in filterfile")
		return !isFilterFilePresent, err
	}
	log.Infof("Successfully wrote filter file (path: %s, selectedTestsCount: %d, isFilterFilePresent: %t)",
		filterFilePath, len(resp.Tests), isFilterFilePresent)
	testMetadata.TotalSelectedTests = resp.SelectedTests
	testMetadata.TotalSelectedTestClass = telemetryutils.CountDistinctSelectedClasses(resp.Tests)
	testMetadata.IsRunTestV2 = true
	return !isFilterFilePresent, nil
}

var userHomeDir = os.UserHomeDir

func writetoBazelrcFile(log *logrus.Logger, fs filesystem.FileSystem) error {
	homeDir, err := userHomeDir()
	if err != nil {
		log.WithError(err).Warnln("could not read home directory; skipping .bazelrc setup, Java/Bazel test instrumentation may be affected")
		return nil
	}

	bazelrcFilePath := filepath.Join(homeDir, ".bazelrc")
	data := "test --test_env=JAVA_TOOL_OPTIONS"

	// There might be possibility of .bazelrc being already present in homeDir so checking this condition as well
	if _, err := os.Stat(bazelrcFilePath); os.IsNotExist(err) {
		f, err := fs.Create(bazelrcFilePath)
		if err != nil {
			log.WithError(err).Errorln(fmt.Sprintf("could not create file %s", bazelrcFilePath))
			return err
		}

		log.Printf("attempting to write %s to %s", data, bazelrcFilePath)
		_, err = f.WriteString(data)
		if err != nil {
			log.WithError(err).Errorln(fmt.Sprintf("could not write %s to file %s", data, bazelrcFilePath))
			return err
		}
	} else {
		file, err := os.OpenFile(bazelrcFilePath, os.O_APPEND|os.O_WRONLY, os.ModeAppend)
		if err != nil {
			log.WithError(err).Errorln(fmt.Sprintf("could not open the file in dir %s", bazelrcFilePath))
			return err
		}
		defer file.Close()

		log.Printf("attempting to write %s to %s", data, bazelrcFilePath)
		_, err = file.WriteString("\n" + data)
		if err != nil {
			log.WithError(err).Errorln(fmt.Sprintf("could not write %s to file %s", data, bazelrcFilePath))
			return err
		}
	}
	return nil
}

// backfillRunTestsV2SelectedTelemetry marks the step as RunTests V2 and uses report
// totals only when setup explicitly identified reports as the selection source.
// This distinguishes full runs from a legitimate zero returned by TI (CI-22586).
func backfillRunTestsV2SelectedTelemetry(
	telemetryData *types.TelemetryData,
	selectedCountsFromReports bool,
) {
	if telemetryData == nil {
		return
	}
	ti := &telemetryData.TestIntelligenceMetaData
	ti.IsRunTestV2 = true
	if selectedCountsFromReports && ti.TotalSelectedTests == 0 && ti.TotalTests > 0 {
		ti.TotalSelectedTests = ti.TotalTests
		ti.TotalSelectedTestClass = ti.TotalTestClasses
	}
}

func collectTestReports(
	ctx context.Context,
	log *logrus.Logger,
	r *api.StartStepRequest,
	stepName string,
	tiConfig *tiCfg.Cfg,
	telemetryData *types.TelemetryData,
) ([]*types.TestCase, error) {
	if len(r.TestReport.Junit.Paths) == 0 {
		// If there are no paths specified, set Paths[0] to include all XML files and all TRX files
		r.TestReport.Junit.Paths = []string{"**/*.xml", "**/*.trx"}
	}

	reportStart := time.Now()
	tests, crErr := collectTestReportsFn(ctx, r.TestReport, r.WorkingDir, stepName, log, reportStart, tiConfig, &telemetryData.TestIntelligenceMetaData, r.Envs)
	if crErr != nil {
		log.WithField("error", crErr).Errorln(fmt.Sprintf("Failed to upload report. Time taken: %s", time.Since(reportStart)))
	}

	return tests, crErr
}

//nolint:gocyclo
func collectTestReportsAndCg(
	ctx context.Context,
	log *logrus.Logger,
	r *api.StartStepRequest,
	start time.Time,
	stepName string,
	tiConfig *tiCfg.Cfg,
	telemetryData *types.TelemetryData,
	envs map[string]string,
) ([]*types.TestCase, error) {
	cgStart := time.Now()

	if len(r.TestReport.Junit.Paths) == 0 {
		// If there are no paths specified, set Paths[0] to include all XML files and all TRX files
		r.TestReport.Junit.Paths = []string{"**/*.xml", "**/*.trx"}
	}

	reportStart := time.Now()

	rerunFailedTests := false

	if envValue, ok := envs[rerunFailedTestsFF]; ok {
		if envValue == "true" {
			rerunFailedTests = true
		}
	}

	// Parse tests from report files
	tests, parseErr := report.ParseTests(r.TestReport, r.WorkingDir, log, r.Envs)
	callgraphRequest := *r
	callgraphRequest.Envs = envs
	cg, cgErr := collectCgFn(ctx, stepName, time.Since(start).Milliseconds(), log, cgStart, tiConfig, outDir, r.ID, tests, rerunFailedTests, &callgraphRequest)
	if cgErr != nil {
		log.WithField("error", cgErr).Errorln(fmt.Sprintf("Unable to collect callgraph. Time taken: %s", time.Since(cgStart)))
		cgErr = fmt.Errorf("failed to collect callgraph: %s", cgErr)
	}

	// Populate FileName in tests using callgraph data if tests don't have file information
	if len(tests) > 0 && tests[0].FileName == "" && cg != nil {
		// Create a map of Class to File from callgraph nodes
		classToFileMap := make(map[string]string)
		for _, node := range cg.Nodes {
			if node.Class != "" && node.File != "" {
				classToFileMap[node.Class] = node.File
			}
		}

		// Populate FileName in tests using the map
		for i := range tests {
			if tests[i].FileName == "" && tests[i].ClassName != "" {
				if fileName, exists := classToFileMap[tests[i].ClassName]; exists {
					tests[i].FileName = fileName
				}
			}
		}
	}

	if parseErr != nil {
		log.WithField("error", parseErr).Errorln(fmt.Sprintf("Failed to parse test reports. Time taken: %s", time.Since(reportStart)))
		// Continue with empty tests slice for callgraph collection
		tests = []*types.TestCase{}
	}

	// Upload tests to TI service (only if parsing was successful)
	var uploadErr error
	if parseErr == nil && len(tests) > 0 {
		uploadErr = report.UploadTests(ctx, tests, stepName, r.TestReport.Kind, tiConfig)
		if uploadErr != nil {
			log.WithField("error", uploadErr).Errorln(fmt.Sprintf("Failed to upload test reports. Time taken: %s", time.Since(reportStart)))
		}
	}

	// Update telemetry data
	if len(tests) > 0 {
		telemetryData.TestIntelligenceMetaData.TotalTests = len(tests)
		telemetryData.TestIntelligenceMetaData.TotalTestClasses = telemetryutils.CountDistinctClasses(tests)
	}

	// Log overall success/failure
	if parseErr != nil || uploadErr != nil {
		log.WithField("parseError", parseErr).WithField("uploadError", uploadErr).
			Errorln(fmt.Sprintf("Test report collection completed with errors. Time taken: %s", time.Since(reportStart)))
	} else {
		log.Infoln(fmt.Sprintf("Successfully collected test reports in %s time", time.Since(reportStart)))
	}

	if len(callgraph.DetectedLanguages) > 0 {
		telemetryData.TestIntelligenceMetaData.Language = callgraph.DetectedLanguages
	}

	return tests, cgErr
}

func sanitizeTestGlobsV2(globStrings []string) []string {
	var result = make([]string, 0)
	for _, globString := range globStrings {
		if globString != "" {
			splitted := strings.Split(globString, ",")
			for _, s := range splitted {
				if s != "" {
					result = append(result, s)
				}
			}
		}
	}
	return result
}
