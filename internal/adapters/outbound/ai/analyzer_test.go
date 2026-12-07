package ai_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Orang2-BU/pantara-back/internal/adapters/outbound/ai"
	"github.com/Orang2-BU/pantara-back/internal/adapters/outbound/cache"
	"github.com/Orang2-BU/pantara-back/internal/config"
	"github.com/Orang2-BU/pantara-back/internal/domain/member"
	"github.com/Orang2-BU/pantara-back/internal/domain/task"
)

func TestTypesafeJevAnalyzerAndFallbackCaching(t *testing.T) {
	var hits atomic.Int32
	var failFirst atomic.Bool
	failFirst.Store(true)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.Header.Get("Authorization") != "Bearer test-jev-key" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var req struct {
			Model     string            `json:"model"`
			State     map[string]string `json:"state"`
			Questions map[string]any    `json:"questions"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if req.Model != "jev-latest" || req.State["title"] == "" || req.Questions["dependency_0"] == nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if failFirst.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"model": "jev-1.14.0",
			"answers": map[string]any{
				"complexity": map[string]any{
					"type":          "choice",
					"choice":        "high",
					"probabilities": map[string]float64{"low": 0.05, "medium": 0.25, "high": 0.70},
				},
				"effort_size": map[string]any{
					"type":          "choice",
					"choice":        "L",
					"probabilities": map[string]float64{"S": 0.05, "M": 0.20, "L": 0.70, "XL": 0.05},
				},
				"skill_0": map[string]any{"type": "noul", "noul": 0.94},
				"level_0": map[string]any{
					"type":          "choice",
					"choice":        "advanced",
					"probabilities": map[string]float64{"beginner": 0.02, "intermediate": 0.13, "advanced": 0.85},
				},
				"skill_1": map[string]any{"type": "noul", "noul": 0.30},
				"level_1": map[string]any{
					"type":          "choice",
					"choice":        "beginner",
					"probabilities": map[string]float64{"beginner": 0.80, "intermediate": 0.15, "advanced": 0.05},
				},
				"dependency_0": map[string]any{"type": "noul", "noul": 0.88},
			},
		})
	}))
	defer srv.Close()

	sec := cache.NewSecurityStore("")
	analyzer := ai.NewTaskDNAnalyzer(ai.AnalyzerConfig{
		TypesafeURL:    srv.URL,
		TypesafeAPIKey: "test-jev-key",
		TypesafeModel:  "jev-latest",
		Timeout:        5 * time.Second,
	}, sec)

	catalog := []member.Competency{
		{ID: "oauth2", Name: "OAuth2 & autentikasi"},
		{ID: "uiux", Name: "UI/UX"},
	}
	openTasks := []task.Task{
		{ID: "TGS-001", Title: "Skema Tabel Token", Status: task.StatusOpen},
	}

	// First call returns 503 -> falls back cleanly WITHOUT caching failure
	fb, err := analyzer.Analyze(context.Background(), "Gateway OAuth2 API", "Bangun gateway OAuth2 produksi", task.PriorityHigh, catalog, openTasks)
	if err != nil {
		t.Fatalf("unexpected error on fallback: %v", err)
	}
	if fb.Prompt != ai.PromptVersion {
		t.Fatalf("expected deterministic fallback prompt, got %q", fb.Prompt)
	}

	// Subsequent call succeeds against Jev API because failure was not cached
	failFirst.Store(false)
	dna, err := analyzer.Analyze(context.Background(), "Gateway OAuth2 API", "Bangun gateway OAuth2 produksi", task.PriorityHigh, catalog, openTasks)
	if err != nil {
		t.Fatalf("analyze via Jev failed: %v", err)
	}
	if dna.Model != "jev-1.14.0" || dna.Prompt != ai.JevPromptVersion {
		t.Fatalf("expected jev-1.14.0 / jev-systemone-v1, got model=%q prompt=%q", dna.Model, dna.Prompt)
	}
	if dna.EffortSize != task.EffortL || dna.Complexity != member.LevelExpert {
		t.Fatalf("unexpected size/complexity: %+v", dna)
	}
	if len(dna.Requirements) != 1 || dna.Requirements[0].CompetencyID != "oauth2" || dna.Requirements[0].Level != member.LevelExpert {
		t.Fatalf("expected only oauth2 level 3 requirement, got %+v", dna.Requirements)
	}
	if len(dna.Dependencies) != 1 || dna.Dependencies[0].TaskID != "TGS-001" {
		t.Fatalf("expected TGS-001 dependency, got %+v", dna.Dependencies)
	}

	// Identical third call hits cache (hits remains 2)
	_, _ = analyzer.Analyze(context.Background(), "Gateway OAuth2 API", "Bangun gateway OAuth2 produksi", task.PriorityHigh, catalog, openTasks)
	if hits.Load() != 2 {
		t.Fatalf("expected cached hit without 3rd HTTP request, got hits=%d", hits.Load())
	}
}

func TestConfigLoadsTypesafeAliases(t *testing.T) {
	t.Setenv("TYPESAFE_API_KEY", "")
	t.Setenv("TYPESAFE_API_URL", "")
	t.Setenv("TYPESAFE_MODEL", "")
	t.Setenv("AI_PROVIDER_URL", "https://api.typesafe.ai")
	t.Setenv("AI_API_KEY", "alias-key")
	t.Setenv("AI_MODEL", "jev-latest")

	cfg := config.Load()
	if cfg.TypesafeAPIKey != "alias-key" {
		t.Fatalf("expected TypesafeAPIKey fallback from AI_API_KEY, got %q", cfg.TypesafeAPIKey)
	}
	if cfg.TypesafeAPIURL != "https://api.typesafe.ai/v1/systemone" {
		t.Fatalf("expected normalized systemone URL, got %q", cfg.TypesafeAPIURL)
	}
	if cfg.TypesafeModel != "jev-latest" {
		t.Fatalf("expected jev-latest model, got %q", cfg.TypesafeModel)
	}
}
