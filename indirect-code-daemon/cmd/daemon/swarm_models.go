package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	swarmModelCacheTTL       = 30 * time.Second
	swarmQuotaLowThreshold   = 20 // <= 20% remaining emits proactive [quota] warning
)

type swarmModelEntry struct {
	ID          string `json:"id"`
	DisplayName string `json:"displayName,omitempty"`
}

type swarmQuotaWindow struct {
	Kind             string   `json:"kind"`
	ResetsAt         string   `json:"resetsAt,omitempty"`
	LimitConfigured  bool     `json:"limitConfigured"`
	Exhausted        bool     `json:"exhausted"`
	RemainingPercent *float64 `json:"remainingPercent,omitempty"`
}

type swarmQuotaSnapshot struct {
	Available        bool               `json:"available"`
	Presentation     string             `json:"presentation,omitempty"` // "usd" | "percent" | "hidden"
	Exhausted        bool               `json:"exhausted"`
	RemainingPercent *float64           `json:"remainingPercent,omitempty"`
	ResetsAt         string             `json:"resetsAt,omitempty"`
	AICreditsCover   bool               `json:"aiCreditsCover,omitempty"`
	Note             string             `json:"note,omitempty"`
	Windows          []swarmQuotaWindow `json:"windows,omitempty"`
	// Optional per-model overrides (used by tests or upstream model-scoped quotas).
	ByModel map[string]swarmModelQuota `json:"byModel,omitempty"`
}

type swarmModelQuota struct {
	Exhausted        bool     `json:"exhausted"`
	RemainingPercent *float64 `json:"remainingPercent,omitempty"`
	ResetsAt         string   `json:"resetsAt,omitempty"`
	AICreditsCover   bool     `json:"aiCreditsCover,omitempty"`
	Note             string   `json:"note,omitempty"`
}

type swarmModelCache struct {
	mu           sync.Mutex
	models       []swarmModelEntry
	modelsAt     time.Time
	quota        swarmQuotaSnapshot
	quotaAt      time.Time
	testModelsFn func(ctx context.Context) ([]swarmModelEntry, error)
	testQuotaFn  func(ctx context.Context) (swarmQuotaSnapshot, error)
}

func (c *swarmModelCache) getModels(ctx context.Context, cfg *DaemonConfig) ([]swarmModelEntry, error) {
	c.mu.Lock()
	testFn := c.testModelsFn
	if testFn == nil && len(c.models) > 0 && time.Since(c.modelsAt) < swarmModelCacheTTL {
		out := append([]swarmModelEntry(nil), c.models...)
		c.mu.Unlock()
		return out, nil
	}
	c.mu.Unlock()

	if testFn != nil {
		entries, err := testFn(ctx)
		if err == nil && len(entries) > 0 {
			c.mu.Lock()
			c.models = append([]swarmModelEntry(nil), entries...)
			c.modelsAt = time.Now()
			c.mu.Unlock()
		}
		return entries, err
	}
	if cfg == nil || strings.TrimSpace(cfg.GatewayURL) == "" || strings.TrimSpace(cfg.DaemonToken) == "" {
		return nil, nil
	}
	base, err := gatewayHTTPBaseURL(cfg.GatewayURL)
	if err != nil {
		return nil, err
	}
	reqCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, base+"/api/indirect-code/models", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+cfg.DaemonToken)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("gateway models returned HTTP %d", resp.StatusCode)
	}
	var payload struct {
		Models []struct {
			ID          string `json:"id"`
			Name        string `json:"name"`
			DisplayName string `json:"display_name"`
		} `json:"models"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&payload); err != nil {
		return nil, err
	}
	entries := make([]swarmModelEntry, 0, len(payload.Models))
	for _, m := range payload.Models {
		if strings.TrimSpace(m.ID) == "" {
			continue
		}
		dn := strings.TrimSpace(m.DisplayName)
		if dn == "" {
			dn = strings.TrimSpace(m.Name)
		}
		if dn == "" {
			dn = m.ID
		}
		entries = append(entries, swarmModelEntry{ID: m.ID, DisplayName: dn})
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].ID < entries[j].ID })

	c.mu.Lock()
	c.models = entries
	c.modelsAt = time.Now()
	c.mu.Unlock()
	return append([]swarmModelEntry(nil), entries...), nil
}

func (c *swarmModelCache) getQuota(ctx context.Context, cfg *DaemonConfig) swarmQuotaSnapshot {
	c.mu.Lock()
	testFn := c.testQuotaFn
	if testFn == nil && !c.quotaAt.IsZero() && time.Since(c.quotaAt) < swarmModelCacheTTL {
		q := c.quota
		c.mu.Unlock()
		return q
	}
	c.mu.Unlock()

	if testFn != nil {
		q, err := testFn(ctx)
		if err != nil {
			return swarmQuotaSnapshot{}
		}
		return q
	}
	if cfg == nil || strings.TrimSpace(cfg.GatewayURL) == "" || strings.TrimSpace(cfg.DaemonToken) == "" {
		return swarmQuotaSnapshot{}
	}
	base, err := gatewayHTTPBaseURL(cfg.GatewayURL)
	if err != nil {
		return swarmQuotaSnapshot{}
	}
	reqCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, base+"/api/indirect-code/quota", nil)
	if err != nil {
		return swarmQuotaSnapshot{}
	}
	req.Header.Set("Authorization", "Bearer "+cfg.DaemonToken)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return swarmQuotaSnapshot{}
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return swarmQuotaSnapshot{}
	}
	var payload struct {
		Success          bool               `json:"success"`
		Presentation     string             `json:"presentation"`
		Exhausted        bool               `json:"exhausted"`
		RemainingPercent *float64           `json:"remainingPercent"`
		ResetsAt         string             `json:"resetsAt"`
		AICreditsCover   bool               `json:"aiCreditsCover"`
		Note             string             `json:"note"`
		Windows          []swarmQuotaWindow `json:"windows"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 256<<10)).Decode(&payload); err != nil || !payload.Success {
		return swarmQuotaSnapshot{}
	}
	q := swarmQuotaSnapshot{
		Available:        true,
		Presentation:     payload.Presentation,
		Exhausted:        payload.Exhausted,
		RemainingPercent: payload.RemainingPercent,
		ResetsAt:         payload.ResetsAt,
		AICreditsCover:   payload.AICreditsCover,
		Note:             payload.Note,
		Windows:          payload.Windows,
	}
	c.mu.Lock()
	c.quota = q
	c.quotaAt = time.Now()
	c.mu.Unlock()
	return q
}

func (c *swarmModelCache) resolveDisplayName(ctx context.Context, cfg *DaemonConfig, modelID string) string {
	if modelID == "" {
		return ""
	}
	entries, err := c.getModels(ctx, cfg)
	if err != nil {
		return ""
	}
	for _, e := range entries {
		if e.ID == modelID {
			return e.DisplayName
		}
	}
	return ""
}

// resolveDisplayNameCached resolves a model's display name from the in-memory
// cache (or in-process test stub) without making any blocking HTTP request.
func (c *swarmModelCache) resolveDisplayNameCached(modelID string) string {
	if modelID == "" {
		return ""
	}
	c.mu.Lock()
	entries := append([]swarmModelEntry(nil), c.models...)
	testFn := c.testModelsFn
	c.mu.Unlock()
	for _, e := range entries {
		if e.ID == modelID {
			return e.DisplayName
		}
	}
	if testFn != nil {
		if list, err := testFn(context.Background()); err == nil {
			for _, e := range list {
				if e.ID == modelID {
					return e.DisplayName
				}
			}
		}
	}
	return ""
}

// checkModelQuota returns an error when modelID has 0% / exhausted quota (and
// is not covered by AI credits).
func (c *swarmModelCache) checkModelQuota(ctx context.Context, cfg *DaemonConfig, modelID string) error {
	q := c.getQuota(ctx, cfg)
	if !q.Available {
		return nil
	}
	mq := quotaForModel(q, modelID)
	exhausted := mq.Exhausted || (mq.RemainingPercent != nil && *mq.RemainingPercent <= 0)
	if exhausted && !mq.AICreditsCover {
		until := mq.ResetsAt
		if until == "" {
			until = "the next budget reset"
		}
		return fmt.Errorf("model %s is out of quota until %s; pick another from swarm{action:\"models\"}", modelID, until)
	}
	return nil
}

// lowQuotaWarning returns a formatted Antigravity-style "[quota] ..." notice
// when the model's remaining quota is strictly positive and <= 20%.
func (c *swarmModelCache) lowQuotaWarning(ctx context.Context, cfg *DaemonConfig, modelID string) string {
	q := c.getQuota(ctx, cfg)
	if !q.Available || modelID == "" {
		return ""
	}
	mq := quotaForModel(q, modelID)
	if mq.RemainingPercent == nil {
		return ""
	}
	pct := int(*mq.RemainingPercent + 0.5)
	if pct <= 0 || pct > swarmQuotaLowThreshold {
		return ""
	}
	resets := mq.ResetsAt
	if resets == "" {
		resets = "next reset"
	}
	return fmt.Sprintf("[quota] model %s is low on quota (%d%% remaining, resets at %s) — check swarm{action:\"models\"} or switch models with swarm{action:\"model\"}.", modelID, pct, resets)
}

func quotaForModel(q swarmQuotaSnapshot, modelID string) swarmModelQuota {
	if modelID != "" && len(q.ByModel) > 0 {
		if mq, ok := q.ByModel[modelID]; ok {
			return mq
		}
	}
	return swarmModelQuota{
		Exhausted:        q.Exhausted,
		RemainingPercent: q.RemainingPercent,
		ResetsAt:         q.ResetsAt,
		AICreditsCover:   q.AICreditsCover,
		Note:             q.Note,
	}
}
