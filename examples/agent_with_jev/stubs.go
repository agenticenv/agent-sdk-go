package main

import (
	"context"
	"strings"
	"sync"
	"time"

	"github.com/agenticenv/agent-sdk-go/pkg/interfaces"
	"github.com/google/uuid"
)

type demoRetriever struct{}

func (demoRetriever) Name() string { return "demo-kb" }

func (demoRetriever) Search(_ context.Context, _ string) ([]interfaces.Document, error) {
	return []interfaces.Document{
		{Content: "Return policy: full refund within 30 days.", Source: "kb/returns", Score: 0.92},
		{Content: "Shipping is free on orders over $50.", Source: "kb/shipping", Score: 0.81},
	}, nil
}

type demoMemory struct {
	mu      sync.RWMutex
	records map[string]interfaces.MemoryEntry
}

func newDemoMemory() *demoMemory {
	return &demoMemory{records: make(map[string]interfaces.MemoryEntry)}
}

func (m *demoMemory) Store(_ context.Context, scope interfaces.MemoryScope, rec interfaces.MemoryRecord, opts ...interfaces.StoreMemoryOption) (string, error) {
	storeOpts := interfaces.StoreMemoryOptions{}
	for _, opt := range opts {
		opt(&storeOpts)
	}
	id := strings.TrimSpace(storeOpts.ID)
	if id == "" {
		id = uuid.NewString()
	}
	now := time.Now().UTC()
	m.mu.Lock()
	defer m.mu.Unlock()
	createdAt := now
	if existing, ok := m.records[id]; ok {
		createdAt = existing.CreatedAt
	}
	m.records[id] = interfaces.MemoryEntry{
		ID: id, Text: rec.Text, Kind: rec.Kind, Scope: scope,
		Metadata: rec.Metadata, ExpiresAt: rec.ExpiresAt,
		CreatedAt: createdAt, UpdatedAt: now,
	}
	return id, nil
}

func (m *demoMemory) Load(_ context.Context, scope interfaces.MemoryScope, query string, opts ...interfaces.LoadMemoryOption) ([]interfaces.MemoryEntry, error) {
	loadOpts := interfaces.LoadMemoryOptions{}
	for _, opt := range opts {
		opt(&loadOpts)
	}
	limit := loadOpts.Limit
	if limit <= 0 {
		limit = 10
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	query = strings.ToLower(strings.TrimSpace(query))
	var out []interfaces.MemoryEntry
	for _, entry := range m.records {
		if entry.Expired() || !demoScopeMatches(entry.Scope, scope) {
			continue
		}
		if query != "" && !strings.Contains(strings.ToLower(entry.Text), query) {
			continue
		}
		out = append(out, entry)
		if len(out) >= limit {
			break
		}
	}
	return out, nil
}

func (m *demoMemory) Clear(_ context.Context, scope interfaces.MemoryScope) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for id, entry := range m.records {
		if demoScopeMatches(entry.Scope, scope) {
			delete(m.records, id)
		}
	}
	return nil
}

func demoScopeMatches(stored, filter interfaces.MemoryScope) bool {
	if filter.UserID != "" && stored.UserID != filter.UserID {
		return false
	}
	if filter.TenantID != "" && stored.TenantID != filter.TenantID {
		return false
	}
	if filter.AgentID != "" && stored.AgentID != filter.AgentID {
		return false
	}
	return true
}

func demoMemoryExtract(_ context.Context, _ []interfaces.Message) ([]interfaces.MemoryRecord, error) {
	return []interfaces.MemoryRecord{{
		Text: "User asked a short question.",
		Kind: "preference",
	}}, nil
}
