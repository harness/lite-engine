package config

import (
	"errors"
	"sync"
	"sync/atomic"

	"github.com/harness/lite-engine/egress/redirect"
	"github.com/harness/ti-client/client"
	"github.com/harness/ti-client/types"

	"github.com/harness/lite-engine/telemetry"
)

var (
	ErrStateNotFound = errors.New("no state found")
)

type stepFeature struct {
	feature types.SavingsFeature
	stepID  string
}

type Cfg struct {
	mu              *sync.Mutex
	ziplocked       int32 // 0 for unlocked, 1 for locked
	client          *client.HTTPClient
	sourceBranch    string
	targetBranch    string
	commitBranch    string
	dataDir         string
	ignoreInstr     bool
	featureStateMap map[stepFeature]types.IntelligenceExecutionState
}

func New(endpoint, token, accountID, orgID, projectID, pipelineID, buildID, stageID, repo, sha, commitLink,
	sourceBranch, targetBranch, commitBranch, dataDir, parentUniqueID string, skipVerify bool, mtlsClientCert, mtlsClientCertKey string) Cfg {
	tiClient := client.NewHTTPClient(
		endpoint, token, accountID, orgID, projectID, pipelineID, buildID, stageID, repo, sha, commitLink, skipVerify, "", mtlsClientCert, mtlsClientCertKey, parentUniqueID)
	// The TI service is control plane: its calls are not sent through the egress proxy.
	redirect.ApplyClient(tiClient.Client)
	cfg := Cfg{
		mu:              &sync.Mutex{},
		ziplocked:       1,
		client:          tiClient,
		sourceBranch:    sourceBranch,
		targetBranch:    targetBranch,
		commitBranch:    commitBranch,
		dataDir:         dataDir,
		ignoreInstr:     false,
		featureStateMap: map[stepFeature]types.IntelligenceExecutionState{},
	}
	return cfg
}

// GetClient returns the TI service client, or nil when none is configured.
// Report and callgraph calls made through it are reported to telemetry.
func (c *Cfg) GetClient() client.Client {
	if c.client == nil {
		return nil
	}
	return instrumentTIClient(c.client, telemetry.Default().Recorder())
}

func (c *Cfg) GetURL() string {
	return c.client.Endpoint
}

func (c *Cfg) GetToken() string {
	return c.client.Token
}

func (c *Cfg) GetAccountID() string {
	return c.client.AccountID
}

func (c *Cfg) GetOrgID() string {
	return c.client.OrgID
}

func (c *Cfg) GetProjectID() string {
	return c.client.ProjectID
}

func (c *Cfg) GetPipelineID() string {
	return c.client.PipelineID
}

func (c *Cfg) GetStageID() string {
	return c.client.StageID
}

func (c *Cfg) GetBuildID() string {
	return c.client.BuildID
}

func (c *Cfg) GetDataDir() string {
	return c.dataDir
}

func (c *Cfg) GetSourceBranch() string {
	return c.sourceBranch
}

func (c *Cfg) GetTargetBranch() string {
	return c.targetBranch
}

func (c *Cfg) GetSha() string {
	return c.client.Sha
}

func (c *Cfg) GetRepo() string {
	return c.client.Repo
}

func (c *Cfg) SetIgnoreInstr(ignoreInstr bool) {
	c.ignoreInstr = ignoreInstr
}

func (c *Cfg) GetIgnoreInstr() bool {
	return c.ignoreInstr
}

func (c *Cfg) WriteFeatureState(stepID string, feature types.SavingsFeature, state types.IntelligenceExecutionState) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.featureStateMap[stepFeature{feature: feature, stepID: stepID}] = state
}

func (c *Cfg) GetFeatureState(stepID string, feature types.SavingsFeature) (types.IntelligenceExecutionState, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if state, ok := c.featureStateMap[stepFeature{feature: feature, stepID: stepID}]; ok {
		return state, nil
	}
	return types.DISABLED, ErrStateNotFound
}

func (c *Cfg) LockZip() {
	atomic.StoreInt32(&c.ziplocked, 1)
}
func (c *Cfg) UnlockZip() {
	atomic.StoreInt32(&c.ziplocked, 0)
}

func (c *Cfg) IsZipLocked() bool {
	return atomic.LoadInt32(&c.ziplocked) == 1
}
