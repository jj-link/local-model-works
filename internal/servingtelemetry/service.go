package servingtelemetry

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/jj-link/local-model-works/internal/deploy"
	"github.com/jj-link/local-model-works/internal/telemetry"
)

// PollInterval is how often the control plane samples serving endpoints.
const PollInterval = 5 * time.Second

// MaxConcurrentProbes bounds the per-collect probe fan-out.
const MaxConcurrentProbes = 8

// AgentReportTTL keeps the poller off a deployment whose node agent reported
// its serving statistics this recently; a probe would overwrite its windows.
const AgentReportTTL = 30 * time.Second

// AgentHorizon bounds how far back an agent may revise a serving window.
const AgentHorizon = 15 * time.Minute

// DeploymentSource lists the narrow set of desired-running healthy/degraded
// deployments that carry a recorded endpoint and its persisted metadata, and
// says which node may report a deployment's agent-read statistics.
// *deploy.Service satisfies this, so the poller needs no recipe re-parsing.
type DeploymentSource interface {
	ListMonitoringTargets(context.Context) ([]deploy.MonitorTarget, error)
	ServingReporter(ctx context.Context, deploymentID, nodeID string) (report deploy.ServingReport, ok bool, err error)
}

// AgentSample is one 5-second serving window read by a node agent for a
// source without a metrics endpoint. A later sample may revise the window.
type AgentSample struct {
	DeploymentID string
	TS           int64
	Payload      []byte
}

// Service runs the five-second serving telemetry poller and persists typed
// samples through the telemetry store. Monitoring never mutates deployment
// observed state.
type Service struct {
	source DeploymentSource
	tel    *telemetry.Service
	prober *Prober

	mu            sync.Mutex
	agentReported map[string]time.Time
}

// New builds the poller. An optional trailing *http.Client overrides the
// production client (two-second timeout, redirects disabled) for tests.
func New(source DeploymentSource, svc *telemetry.Service, client ...*http.Client) *Service {
	httpClient := defaultClient()
	if len(client) > 0 && client[0] != nil {
		httpClient = client[0]
	}
	return &Service{
		source:        source,
		tel:           svc,
		prober:        NewProber(httpClient),
		agentReported: map[string]time.Time{},
	}
}

func defaultClient() *http.Client {
	return &http.Client{
		Timeout: 2 * time.Second,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse // redirects disabled: GET-only probes
		},
	}
}

// Run collects immediately and then on every poll interval until ctx ends.
func (s *Service) Run(ctx context.Context) {
	_ = s.Collect(ctx, time.Now())
	ticker := time.NewTicker(PollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			_ = s.Collect(ctx, time.Now())
		}
	}
}

// Collect probes every eligible deployment and persists the resulting samples.
// The source already narrows to desired-running healthy/degraded deployments
// with a recorded endpoint; concurrent probes are capped.
func (s *Service) Collect(ctx context.Context, now time.Time) error {
	targets, err := s.source.ListMonitoringTargets(ctx)
	if err != nil {
		return err
	}
	if len(targets) == 0 {
		return nil
	}

	workers := len(targets)
	if workers > MaxConcurrentProbes {
		workers = MaxConcurrentProbes
	}
	jobc := make(chan deploy.MonitorTarget)
	var wg sync.WaitGroup
	var mu sync.Mutex
	var probeErr error
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for dep := range jobc {
				payload := s.prober.Probe(ctx, dep)
				s.annotateModel(&payload, dep)
				if err := s.tel.IngestServing(ctx, dep.ID, now.Unix(), payload); err != nil {
					mu.Lock()
					if probeErr == nil {
						probeErr = err
					}
					mu.Unlock()
				}
			}
		}()
	}
	for _, t := range targets {
		// The source query already requires a recorded endpoint; keep a
		// defensive guard so a malformed target is never probed against ":0".
		// A deployment whose node agent reports its statistics is not probed.
		if t.Endpoint.Host == "" || t.Endpoint.Port == 0 || s.agentReporting(t.ID, now) {
			continue
		}
		jobc <- t
	}
	close(jobc)
	wg.Wait()
	return probeErr
}

// annotateModel prefers the persisted endpoint model identity (survives
// restart) over whatever the probe derived. Empty legacy metadata leaves the
// probe-derived /v1/models identity in place.
func (s *Service) annotateModel(p *telemetry.ServingPayload, t deploy.MonitorTarget) {
	if t.EndpointModel != "" {
		p.ModelID = t.EndpointModel
	}
}

// IngestAgent stores serving windows that nodeID's agent read. Samples for a
// deployment that does not run on nodeID, outside the revision horizon, or
// with an unreadable payload are rejected; the rest are stored with the
// deployment's persisted model and its configured slot count and context
// length, which take precedence over values the agent read.
func (s *Service) IngestAgent(ctx context.Context, nodeID string, samples []AgentSample, now time.Time) error {
	type reporter struct {
		report deploy.ServingReport
		ok     bool
	}
	reporters := map[string]reporter{}
	var firstErr error
	for _, sample := range samples {
		r, known := reporters[sample.DeploymentID]
		if !known {
			report, ok, err := s.source.ServingReporter(ctx, sample.DeploymentID, nodeID)
			if err != nil {
				return err
			}
			r = reporter{report, ok}
			reporters[sample.DeploymentID] = r
			if !ok {
				firstErr = cmpErr(firstErr, fmt.Errorf("serving telemetry: deployment %s does not run on node %s", sample.DeploymentID, nodeID))
			}
		}
		if !r.ok {
			continue
		}
		at := time.Unix(sample.TS, 0)
		if at.Before(now.Add(-AgentHorizon-PollInterval)) || at.After(now.Add(PollInterval)) {
			firstErr = cmpErr(firstErr, fmt.Errorf("serving telemetry: window %d outside the revision horizon", sample.TS))
			continue
		}
		var payload telemetry.ServingPayload
		if err := json.Unmarshal(sample.Payload, &payload); err != nil || payload.Backend == "" {
			firstErr = cmpErr(firstErr, fmt.Errorf("serving telemetry: unreadable payload for %s", sample.DeploymentID))
			continue
		}
		if r.report.Model != "" {
			payload.ModelID = r.report.Model
		}
		// The deployment's own settings are authoritative; the agent's values
		// from the engine log only fill in when the settings do not state them.
		if r.report.Slots > 0 {
			payload.SlotsTotal = r.report.Slots
		}
		if r.report.Context > 0 {
			payload.ContextLength = r.report.Context
		}
		s.mu.Lock()
		s.agentReported[sample.DeploymentID] = now
		s.mu.Unlock()
		if err := s.tel.IngestServing(ctx, sample.DeploymentID, sample.TS, payload); err != nil {
			return err
		}
	}
	return firstErr
}

func (s *Service) agentReporting(deploymentID string, now time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	at, ok := s.agentReported[deploymentID]
	if ok && now.Sub(at) > AgentReportTTL {
		delete(s.agentReported, deploymentID)
		return false
	}
	return ok
}

func cmpErr(current, next error) error {
	if current != nil {
		return current
	}
	return next
}
