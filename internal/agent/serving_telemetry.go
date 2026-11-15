package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"sync"
	"time"

	"github.com/jj-link/local-model-works/internal/runtime"
	agentv1 "github.com/jj-link/local-model-works/proto/agent/v1"
)

// Serving statistics for sources without a metrics endpoint are read on the
// coordinator by the agent and attached to its node telemetry. The controller
// stores each sample as that deployment's 5-second serving window.

const (
	servingPollPeriod = time.Second
	servingWindow     = 5 * time.Second
	// servingHorizon bounds how far back a completed request may revise
	// earlier windows, and how long request history is kept.
	servingHorizon = 15 * time.Minute
)

// servingPayload mirrors the controller's telemetry.ServingPayload JSON. The
// agent must not import the controller's storage package.
type servingPayload struct {
	Available           bool     `json:"available"`
	Backend             string   `json:"backend"`
	GenerationTPS       *float64 `json:"generation_tps"`
	PrefillTPS          *float64 `json:"prefill_tps"`
	RequestsRunning     int32    `json:"requests_running,omitempty"`
	RequestsWaiting     *int32   `json:"requests_waiting,omitempty"`
	SlotsActive         int32    `json:"slots_active,omitempty"`
	SlotsTotal          int32    `json:"slots_total,omitempty"`
	KVCacheUsageRatio   *float64 `json:"kv_cache_usage_ratio"`
	PrefixCacheHitRatio *float64 `json:"prefix_cache_hit_ratio"`
	TTFTP95Seconds      *float64 `json:"ttft_p95_seconds"`
	E2EP95Seconds       *float64 `json:"e2e_p95_seconds"`
	ITLP95Seconds       *float64 `json:"itl_p95_seconds"`
	SpecAcceptanceRatio *float64 `json:"spec_acceptance_ratio"`
	ContextLength       int32    `json:"context_length,omitempty"`
	ErrorCode           *string  `json:"error_code"`
	Error               *string  `json:"error"`
}

// servingReader follows one deployment's statistics source.
type servingReader interface {
	// poll reads what the source added since the last call and returns the
	// 5-second windows (start times) whose payload may have changed.
	poll(now time.Time) map[int64]servingPayload
}

type servingKey struct {
	deployment string
	ts         int64
}

type servingCollector struct {
	sources func() []runtime.ServingSource

	mu      sync.Mutex
	readers map[string]servingReader
	sent    map[servingKey][]byte
	pending map[servingKey][]byte
}

func newServingCollector(rt runtime.Runtime) *servingCollector {
	c := &servingCollector{readers: map[string]servingReader{}, sent: map[servingKey][]byte{}, pending: map[servingKey][]byte{}}
	if lister, ok := rt.(interface {
		ServingTelemetrySources() []runtime.ServingSource
	}); ok {
		c.sources = lister.ServingTelemetrySources
	}
	return c
}

func (c *servingCollector) run(ctx context.Context) {
	if c.sources == nil {
		return
	}
	ticker := time.NewTicker(servingPollPeriod)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			c.poll(now)
		}
	}
}

func (c *servingCollector) poll(now time.Time) {
	live := map[string]bool{}
	for _, source := range c.sources() {
		if source.DeploymentID == "" || source.Format != "dsgb10" {
			continue
		}
		live[source.DeploymentID] = true
		c.mu.Lock()
		reader := c.readers[source.DeploymentID]
		if reader == nil {
			reader = newDSGB10Reader(source.Env)
			c.readers[source.DeploymentID] = reader
		}
		c.mu.Unlock()
		windows := reader.poll(now)
		c.mu.Lock()
		for ts, payload := range windows {
			data, err := json.Marshal(payload)
			if err != nil {
				continue
			}
			key := servingKey{source.DeploymentID, ts}
			if bytes.Equal(c.sent[key], data) {
				continue
			}
			c.sent[key], c.pending[key] = data, data
		}
		c.mu.Unlock()
	}
	oldest := now.Add(-servingHorizon).Unix()
	c.mu.Lock()
	for deployment := range c.readers {
		if !live[deployment] {
			delete(c.readers, deployment)
		}
	}
	for key := range c.sent {
		if key.ts < oldest || !live[key.deployment] {
			delete(c.sent, key)
		}
	}
	c.mu.Unlock()
}

// drain hands every changed window to the next node telemetry message.
func (c *servingCollector) drain() []*agentv1.ServingTelemetrySample {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.pending) == 0 {
		return nil
	}
	out := make([]*agentv1.ServingTelemetrySample, 0, len(c.pending))
	for key, data := range c.pending {
		out = append(out, &agentv1.ServingTelemetrySample{DeploymentId: key.deployment, Ts: key.ts, Payload: data})
	}
	clear(c.pending)
	return out
}

func windowStart(t time.Time) int64 {
	ts := t.Unix()
	return ts - ts%int64(servingWindow/time.Second)
}
