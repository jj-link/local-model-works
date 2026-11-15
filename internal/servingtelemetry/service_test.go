package servingtelemetry

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jj-link/local-model-works/internal/db"
	"github.com/jj-link/local-model-works/internal/deploy"
	"github.com/jj-link/local-model-works/internal/telemetry"
)

type fakeSource struct {
	deps []deploy.MonitorTarget
	// hosts maps a deployment to the node allowed to report its statistics.
	hosts map[string]string
}

func (f *fakeSource) ListMonitoringTargets(context.Context) ([]deploy.MonitorTarget, error) {
	return f.deps, nil
}

func (f *fakeSource) ServingReporter(_ context.Context, deploymentID, nodeID string) (deploy.ServingReport, bool, error) {
	return deploy.ServingReport{Model: "persisted-model", Slots: 12, Context: 524288}, f.hosts[deploymentID] == nodeID, nil
}

func openServingStore(t *testing.T) (*telemetry.Service, *sql.DB, *db.Queries) {
	t.Helper()
	ctx := context.Background()
	database, err := db.Open(ctx, filepath.Join(t.TempDir(), "lmw.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })
	q := db.New(database)
	return telemetry.New(database, q), database, q
}

func createDeploymentRow(t *testing.T, database *sql.DB, id string) {
	t.Helper()
	ctx := context.Background()
	if _, err := database.ExecContext(ctx, `INSERT OR IGNORE INTO recipes (digest, name, version, manifest) VALUES (?,?,?,?)`, "r1", "r", "1", "{}"); err != nil {
		t.Fatal(err)
	}
	if _, err := database.ExecContext(ctx, `INSERT INTO deployments (id, recipe_digest, parameters, placement, desired_state, observed_state) VALUES (?,?,?,?,?,?)`, id, "r1", "p", id, "running", "healthy"); err != nil {
		t.Fatal(err)
	}
}

func TestCollectFiltersAndPersists(t *testing.T) {
	ctx := context.Background()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, "vllm:generation_tokens_total 1\n")
	}))
	defer srv.Close()

	tel, database, _ := openServingStore(t)
	for _, id := range []string{"d-healthy", "d-noendpoint", "d-preparing"} {
		createDeploymentRow(t, database, id)
	}
	source := &fakeSource{deps: []deploy.MonitorTarget{
		{ID: "d-healthy", DesiredState: "running", ObservedState: "healthy", Endpoint: deploy.Endpoint{Host: "127.0.0.1", Port: int32(portOf(srv.URL))}},
		{ID: "d-noendpoint", DesiredState: "running", ObservedState: "healthy"},
	}}
	svc := New(source, tel, srv.Client())
	svc.prober.now = func() time.Time { return time.Unix(1_800_000_000, 0) }
	if err := svc.Collect(ctx, time.Unix(1_800_000_000, 0)); err != nil {
		t.Fatal(err)
	}
	latest, err := tel.LatestServing(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := latest["d-healthy"]; !ok {
		t.Fatalf("healthy not probed: %v", latest)
	}
	for _, skipped := range []string{"d-noendpoint"} {
		if _, ok := latest[skipped]; ok {
			t.Fatalf("skipped deployment %s was probed", skipped)
		}
	}
}

func TestCollectMinuteAggregationAndBatching(t *testing.T) {
	ctx := context.Background()
	tel, database, _ := openServingStore(t)
	createDeploymentRow(t, database, "dep-a")
	createDeploymentRow(t, database, "dep-b")

	base := time.Unix(1_800_000_000, 0)
	if err := tel.IngestServing(ctx, "dep-a", base.Unix(), telemetry.ServingPayload{
		Available: true, Backend: "vllm", ModelID: "m", GenerationTPS: new(float64(10)),
	}); err != nil {
		t.Fatal(err)
	}
	if err := tel.IngestServing(ctx, "dep-b", base.Unix(), telemetry.ServingPayload{
		Available: true, Backend: "sglang", ModelID: "s", GenerationTPS: new(float64(20)),
	}); err != nil {
		t.Fatal(err)
	}
	// A second sample for dep-a floors into the same minute.
	if err := tel.IngestServing(ctx, "dep-a", base.Add(5*time.Second).Unix(), telemetry.ServingPayload{
		Available: true, Backend: "vllm", ModelID: "m", GenerationTPS: new(float64(30)),
	}); err != nil {
		t.Fatal(err)
	}

	hist, err := tel.ServingHistory(ctx, "dep-a", "1m", 0, base.Add(time.Minute).Unix(), 100)
	if err != nil || len(hist) != 1 {
		t.Fatalf("hist=%v err=%v", hist, err)
	}
	if *hist[0].Payload.GenerationTPS != 20 {
		t.Fatalf("minute gen=%v want 20", *hist[0].Payload.GenerationTPS)
	}

	latest, err := tel.LatestServing(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(latest) != 2 {
		t.Fatalf("latest count=%d want 2", len(latest))
	}
	if *latest["dep-a"].Payload.GenerationTPS != 30 {
		t.Fatalf("latest dep-a gen=%v want 30", *latest["dep-a"].Payload.GenerationTPS)
	}
}

// An agent-read window is stored only from the deployment's own node, and it
// keeps the poller from overwriting that deployment's windows with a probe.
func TestIngestAgentAcceptsOnlyTheHostingNodeAndPausesProbing(t *testing.T) {
	ctx := context.Background()
	var probed atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		probed.Store(true)
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()
	tel, database, _ := openServingStore(t)
	createDeploymentRow(t, database, "dep")
	source := &fakeSource{
		deps:  []deploy.MonitorTarget{{ID: "dep", DesiredState: "running", ObservedState: "healthy", Endpoint: deploy.Endpoint{Host: "127.0.0.1", Port: int32(portOf(srv.URL))}}},
		hosts: map[string]string{"dep": "head"},
	}
	svc := New(source, tel, srv.Client())
	now := time.Unix(1_800_000_000, 0)
	// The agent's slot count and context are stale (an earlier engine layout);
	// the deployment's configured values replace them.
	sample := AgentSample{DeploymentID: "dep", TS: now.Unix() - 5, Payload: []byte(`{"available":true,"backend":"dsgb10","generation_tps":42,"slots_total":16,"context_length":1048576}`)}

	if err := svc.IngestAgent(ctx, "worker", []AgentSample{sample}, now); err == nil {
		t.Fatal("a node the deployment does not run on was accepted")
	}
	if latest, _ := tel.LatestServing(ctx); len(latest) != 0 {
		t.Fatalf("rejected sample stored: %v", latest)
	}
	if err := svc.IngestAgent(ctx, "head", []AgentSample{sample}, now); err != nil {
		t.Fatal(err)
	}
	latest, err := tel.LatestServing(ctx)
	if err != nil {
		t.Fatal(err)
	}
	got := latest["dep"].Payload
	if got.GenerationTPS == nil || *got.GenerationTPS != 42 || got.ModelID != "persisted-model" || got.SlotsTotal != 12 || got.ContextLength != 524288 {
		t.Fatalf("stored payload = %+v", got)
	}
	if err := svc.Collect(ctx, now); err != nil {
		t.Fatal(err)
	}
	if probed.Load() {
		t.Fatal("poller probed a deployment its agent reports")
	}
	if err := svc.Collect(ctx, now.Add(AgentReportTTL+time.Second)); err != nil {
		t.Fatal(err)
	}
	if !probed.Load() {
		t.Fatal("poller never resumed after the agent stopped reporting")
	}
}
