package ai

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"sort"
	"strings"
	"time"

	"golang.org/x/sync/errgroup"
	"golang.org/x/sync/singleflight"

	"github.com/Orang2-BU/pantara-back/internal/application/port"
	"github.com/Orang2-BU/pantara-back/internal/domain/engine"
	"github.com/Orang2-BU/pantara-back/internal/domain/member"
	"github.com/Orang2-BU/pantara-back/internal/domain/task"
)

const (
	PromptVersion        = "taskdna-v1"
	JevPromptVersion     = "jev-systemone-v1"
	DefaultTypesafeURL   = "https://api.typesafe.ai/v1/systemone"
	DefaultTypesafeModel = "jev-latest"
	SamplesCount         = 5
	CacheTTL             = 24 * time.Hour
	maxJevResponseBytes  = 1 << 20
)

// AnalyzerConfig configures either Typesafe Jev (/v1/systemone) or OpenAI-compatible Task DNA extraction.
type AnalyzerConfig struct {
	ProviderURL               string
	APIKey                    string
	Model                     string
	Timeout                   time.Duration
	TypesafeURL               string
	TypesafeAPIKey            string
	TypesafeModel             string
	RelevanceThreshold        float64
	RelevanceReviewThreshold  float64
	DependencyThreshold       float64
	DependencyReviewThreshold float64
}

// HybridTaskDNAnalyzer prefers Typesafe Jev when configured, then 5-sample OpenAI LLM,
// deduplicated with singleflight and SHA-256 cached, falling back safely to deterministic analysis.
type HybridTaskDNAnalyzer struct {
	providerURL               string
	apiKey                    string
	model                     string
	typesafeURL               string
	typesafeAPIKey            string
	typesafeModel             string
	relevanceThreshold        float64
	relevanceReviewThreshold  float64
	dependencyThreshold       float64
	dependencyReviewThreshold float64
	timeout                   time.Duration
	cache                     port.SecurityStore
	client                    *http.Client
	sf                        singleflight.Group
}

func NewHybridTaskDNAnalyzer(providerURL, apiKey, model string, timeout time.Duration, cache port.SecurityStore) *HybridTaskDNAnalyzer {
	return NewTaskDNAnalyzer(AnalyzerConfig{
		ProviderURL: providerURL,
		APIKey:      apiKey,
		Model:       model,
		Timeout:     timeout,
	}, cache)
}

func NewTaskDNAnalyzer(cfg AnalyzerConfig, cache port.SecurityStore) *HybridTaskDNAnalyzer {
	if cfg.Timeout <= 0 {
		cfg.Timeout = 15 * time.Second
	}
	if cfg.Model == "" {
		cfg.Model = "gpt-4o-mini"
	}
	if strings.TrimSpace(cfg.TypesafeURL) == "" {
		cfg.TypesafeURL = DefaultTypesafeURL
	}
	if strings.TrimSpace(cfg.TypesafeModel) == "" {
		cfg.TypesafeModel = DefaultTypesafeModel
	}
	if cfg.RelevanceThreshold <= 0 {
		cfg.RelevanceThreshold = 0.8
	}
	if cfg.RelevanceReviewThreshold <= 0 {
		cfg.RelevanceReviewThreshold = 0.6
	}
	if cfg.DependencyThreshold <= 0 {
		cfg.DependencyThreshold = 0.8
	}
	if cfg.DependencyReviewThreshold <= 0 {
		cfg.DependencyReviewThreshold = 0.5
	}
	return &HybridTaskDNAnalyzer{
		providerURL:               strings.TrimRight(strings.TrimSpace(cfg.ProviderURL), "/"),
		apiKey:                    strings.TrimSpace(cfg.APIKey),
		model:                     strings.TrimSpace(cfg.Model),
		typesafeURL:               strings.TrimRight(strings.TrimSpace(cfg.TypesafeURL), "/"),
		typesafeAPIKey:            strings.TrimSpace(cfg.TypesafeAPIKey),
		typesafeModel:             strings.TrimSpace(cfg.TypesafeModel),
		relevanceThreshold:        cfg.RelevanceThreshold,
		relevanceReviewThreshold:  cfg.RelevanceReviewThreshold,
		dependencyThreshold:       cfg.DependencyThreshold,
		dependencyReviewThreshold: cfg.DependencyReviewThreshold,
		timeout:                   cfg.Timeout,
		cache:                     cache,
		client:                    &http.Client{Timeout: cfg.Timeout},
	}
}

func computeInputHash(mode, title, description string, priority task.Priority, catalog []member.Competency, openTasks []task.Task) string {
	h := sha256.New()
	h.Write([]byte(mode))
	h.Write([]byte{0})
	h.Write([]byte(title))
	h.Write([]byte{0})
	h.Write([]byte(description))
	h.Write([]byte{0})
	h.Write([]byte(priority))
	ids := make([]string, len(catalog))
	for i, c := range catalog {
		ids[i] = c.ID
	}
	sort.Strings(ids)
	for _, id := range ids {
		h.Write([]byte{0})
		h.Write([]byte(id))
	}
	if len(openTasks) > 0 {
		pairs := make([]string, 0, len(openTasks))
		for _, ot := range openTasks {
			pairs = append(pairs, ot.ID+"\x01"+ot.Title)
		}
		sort.Strings(pairs)
		for _, p := range pairs {
			h.Write([]byte{0})
			h.Write([]byte(p))
		}
	}
	return hex.EncodeToString(h.Sum(nil))
}

func (a *HybridTaskDNAnalyzer) providerMode() string {
	if a.typesafeAPIKey != "" {
		return JevPromptVersion + ":" + a.typesafeModel
	}
	if a.providerURL != "" && a.apiKey != "" {
		return PromptVersion + ":" + a.model
	}
	return PromptVersion + ":det"
}

// Analyze produces structured TaskDNA, never failing if external AI is disabled or unreachable.
func (a *HybridTaskDNAnalyzer) Analyze(
	ctx context.Context,
	title, description string,
	priority task.Priority,
	catalog []member.Competency,
	tasks []task.Task,
) (task.TaskDNA, error) {
	openTasks := prepareCandidateTasks(tasks)
	hash := computeInputHash(a.providerMode(), title, description, priority, catalog, openTasks)
	if a.cache != nil {
		if cached, hit, _ := a.cache.GetCachedDNA(ctx, hash); hit && cached != nil {
			cp := *cached
			cp.InputHash = hash
			return cp, nil
		}
	}

	val, err, _ := a.sf.Do(hash, func() (any, error) {
		var dna task.TaskDNA
		cacheResult := true
		switch {
		case a.typesafeAPIKey != "":
			if jevDNA, jevErr := a.analyzeViaTypesafeJev(ctx, title, description, catalog, openTasks); jevErr == nil {
				dna = jevDNA
			} else {
				dna = engine.AnalyzeDNADeterministic(title, description, priority, catalog)
				dna.Prompt = PromptVersion
				cacheResult = false
			}
		case a.providerURL != "" && a.apiKey != "":
			if llmDNA, llmErr := a.analyzeViaLLM(ctx, title, description, catalog); llmErr == nil {
				dna = llmDNA
				dna.Prompt = PromptVersion
			} else {
				dna = engine.AnalyzeDNADeterministic(title, description, priority, catalog)
				dna.Prompt = PromptVersion
				cacheResult = false
			}
		default:
			dna = engine.AnalyzeDNADeterministic(title, description, priority, catalog)
			dna.Prompt = PromptVersion
		}
		dna.InputHash = hash
		if cacheResult && a.cache != nil {
			_ = a.cache.SetCachedDNA(context.Background(), hash, dna, CacheTTL)
		}
		return dna, nil
	})
	if err != nil {
		fallback := engine.AnalyzeDNADeterministic(title, description, priority, catalog)
		fallback.InputHash = hash
		fallback.Prompt = PromptVersion
		return fallback, nil
	}
	return val.(task.TaskDNA), nil
}

func prepareCandidateTasks(tasks []task.Task) []task.Task {
	if len(tasks) == 0 {
		return nil
	}
	out := make([]task.Task, 0, len(tasks))
	seen := make(map[string]bool, len(tasks))
	for _, t := range tasks {
		id := strings.TrimSpace(t.ID)
		title := strings.TrimSpace(t.Title)
		if id == "" || title == "" || t.IsContainer || t.Status == task.StatusDone || seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, t)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	if len(out) > 10 {
		out = out[:10]
	}
	return out
}

func validProb(v float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0) && v >= 0 && v <= 1
}

type jevAnswer struct {
	Type          string             `json:"type"`
	Choice        string             `json:"choice,omitempty"`
	Confidence    *float64           `json:"confidence,omitempty"`
	Probabilities map[string]float64 `json:"probabilities,omitempty"`
	Noul          *float64           `json:"noul,omitempty"`
}

func (a *HybridTaskDNAnalyzer) analyzeViaTypesafeJev(
	ctx context.Context,
	title, description string,
	catalog []member.Competency,
	openTasks []task.Task,
) (task.TaskDNA, error) {
	if strings.TrimSpace(title) == "" {
		return task.TaskDNA{}, fmt.Errorf("empty title")
	}
	skills := make([]member.Competency, 0, len(catalog))
	for _, c := range catalog {
		if strings.TrimSpace(c.ID) != "" && strings.TrimSpace(c.Name) != "" {
			skills = append(skills, c)
		}
		if len(skills) == 30 {
			break
		}
	}
	if len(skills) == 0 {
		return task.TaskDNA{}, fmt.Errorf("empty competency catalog")
	}

	questions := map[string]any{
		"complexity": map[string]any{
			"type":         "choice",
			"instructions": "How complex is the described work?",
			"criteria": map[string]string{
				"low":    "Straightforward, well-defined work",
				"medium": "Several steps or some unknowns",
				"high":   "Many interdependent steps or significant unknowns",
			},
		},
		"effort_size": map[string]any{
			"type":         "choice",
			"instructions": "What is the rough effort size of the described work? Do not calculate hours.",
			"criteria": map[string]string{
				"S":  "Small, one focused unit of work",
				"M":  "Medium, several steps",
				"L":  "Large, sustained work",
				"XL": "Very large, should likely be split",
			},
		},
	}
	for i, c := range skills {
		questions[fmt.Sprintf("skill_%d", i)] = map[string]any{
			"type": "noul",
			"instructions": map[string]string{
				"question": "Does the described work require this skill?",
				"skill":    c.Name,
				"focus":    "Judge the work, not a potential assignee.",
			},
		}
		questions[fmt.Sprintf("level_%d", i)] = map[string]any{
			"type": "choice",
			"instructions": map[string]string{
				"question": "What minimum proficiency is needed if this skill is required?",
				"skill":    c.Name,
			},
			"criteria": map[string]string{
				"beginner":     "Can follow clear instructions with guidance",
				"intermediate": "Can complete ordinary work independently",
				"advanced":     "Can handle unfamiliar or difficult work independently",
			},
		}
	}
	for i, ot := range openTasks {
		questions[fmt.Sprintf("dependency_%d", i)] = map[string]any{
			"type": "noul",
			"instructions": map[string]any{
				"question": "Does the new task depend on this open task being completed first?",
				"candidate": map[string]string{
					"id":    ot.ID,
					"title": ot.Title,
				},
			},
		}
	}

	reqBody := map[string]any{
		"model": a.typesafeModel,
		"state": map[string]string{
			"title":       title,
			"description": description,
		},
		"questions": questions,
	}
	rawBody, err := json.Marshal(reqBody)
	if err != nil {
		return task.TaskDNA{}, err
	}

	callCtx, cancel := context.WithTimeout(ctx, a.timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(callCtx, http.MethodPost, a.typesafeURL, bytes.NewReader(rawBody))
	if err != nil {
		return task.TaskDNA{}, err
	}
	req.Header.Set("Authorization", "Bearer "+a.typesafeAPIKey)
	req.Header.Set("Content-Type", "application/json")

	resp, err := a.client.Do(req)
	if err != nil {
		return task.TaskDNA{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return task.TaskDNA{}, fmt.Errorf("typesafe status %d", resp.StatusCode)
	}

	rawResp, err := io.ReadAll(io.LimitReader(resp.Body, maxJevResponseBytes+1))
	if err != nil {
		return task.TaskDNA{}, err
	}
	if len(rawResp) > maxJevResponseBytes {
		return task.TaskDNA{}, fmt.Errorf("typesafe response too large")
	}

	var envelope struct {
		Model   string               `json:"model"`
		Answers map[string]jevAnswer `json:"answers"`
	}
	if err := json.Unmarshal(rawResp, &envelope); err != nil {
		return task.TaskDNA{}, err
	}
	if len(envelope.Answers) == 0 {
		return task.TaskDNA{}, fmt.Errorf("empty typesafe answers")
	}

	parseChoice := func(key string, allowed ...string) (string, float64, error) {
		ans, ok := envelope.Answers[key]
		if !ok || ans.Type != "choice" || len(ans.Probabilities) != len(allowed) {
			return "", 0, fmt.Errorf("invalid choice answer %s", key)
		}
		validChoice := false
		for _, opt := range allowed {
			p, exists := ans.Probabilities[opt]
			if !exists || !validProb(p) {
				return "", 0, fmt.Errorf("invalid choice probability %s.%s", key, opt)
			}
			if opt == ans.Choice {
				validChoice = true
			}
		}
		if !validChoice {
			return "", 0, fmt.Errorf("unexpected choice %s=%s", key, ans.Choice)
		}
		return ans.Choice, ans.Probabilities[ans.Choice], nil
	}

	compChoice, _, err := parseChoice("complexity", "low", "medium", "high")
	if err != nil {
		return task.TaskDNA{}, err
	}
	complexity := member.LevelBasic
	switch compChoice {
	case "medium":
		complexity = member.LevelIndep
	case "high":
		complexity = member.LevelExpert
	}

	effortChoice, effortProb, err := parseChoice("effort_size", "S", "M", "L", "XL")
	if err != nil {
		return task.TaskDNA{}, err
	}
	effortSize := task.EffortSize(effortChoice)

	reqs := make([]task.Requirement, 0, len(skills))
	for i, c := range skills {
		sAns, ok := envelope.Answers[fmt.Sprintf("skill_%d", i)]
		if !ok || sAns.Type != "noul" || sAns.Noul == nil || !validProb(*sAns.Noul) {
			return task.TaskDNA{}, fmt.Errorf("invalid skill_%d noul", i)
		}
		lvlChoice, lvlProb, err := parseChoice(fmt.Sprintf("level_%d", i), "beginner", "intermediate", "advanced")
		if err != nil {
			return task.TaskDNA{}, err
		}
		rel := *sAns.Noul
		if rel < a.relevanceReviewThreshold {
			continue
		}
		lvl := member.LevelBasic
		switch lvlChoice {
		case "intermediate":
			lvl = member.LevelIndep
		case "advanced":
			lvl = member.LevelExpert
		}
		effP := rel
		if lvlProb < a.relevanceThreshold && lvlProb < effP {
			effP = lvlProb
		}
		reqs = append(reqs, task.Requirement{
			CompetencyID: c.ID,
			Level:        lvl,
			P:            engine.Round2(effP),
			Quote:        c.Name,
		})
	}
	sort.SliceStable(reqs, func(i, j int) bool {
		if reqs[i].P != reqs[j].P {
			return reqs[i].P > reqs[j].P
		}
		return reqs[i].CompetencyID < reqs[j].CompetencyID
	})
	if len(reqs) > 10 {
		reqs = reqs[:10]
	}

	deps := make([]task.Dependency, 0, len(openTasks))
	for i, ot := range openTasks {
		dAns, ok := envelope.Answers[fmt.Sprintf("dependency_%d", i)]
		if !ok || dAns.Type != "noul" || dAns.Noul == nil || !validProb(*dAns.Noul) {
			return task.TaskDNA{}, fmt.Errorf("invalid dependency_%d noul", i)
		}
		prob := *dAns.Noul
		if prob >= a.dependencyReviewThreshold {
			deps = append(deps, task.Dependency{
				TaskID: ot.ID,
				P:      engine.Round2(prob),
			})
		}
	}
	sort.SliceStable(deps, func(i, j int) bool {
		if deps[i].P != deps[j].P {
			return deps[i].P > deps[j].P
		}
		return deps[i].TaskID < deps[j].TaskID
	})
	if len(deps) > 10 {
		deps = deps[:10]
	}

	usedModel := strings.TrimSpace(envelope.Model)
	if usedModel == "" {
		usedModel = a.typesafeModel
	}
	return task.TaskDNA{
		Requirements:     reqs,
		EffortSize:       effortSize,
		EffortP:          engine.Round2(effortProb),
		EffortHours:      task.EffortHoursForSize(effortSize),
		Complexity:       complexity,
		ComplexitySpread: 0,
		Dependencies:     deps,
		Model:            usedModel,
		Prompt:           JevPromptVersion,
		Confirmed:        false,
	}, nil
}

type llmSampleResponse struct {
	Requirements []struct {
		CompetencyID string `json:"competencyId"`
		Level        int    `json:"level"`
		Quote        string `json:"quote"`
	} `json:"requirements"`
	EffortSize string `json:"effortSize"`
	Complexity int    `json:"complexity"`
}

func (a *HybridTaskDNAnalyzer) analyzeViaLLM(
	ctx context.Context,
	title, description string,
	catalog []member.Competency,
) (task.TaskDNA, error) {
	ctx, cancel := context.WithTimeout(ctx, a.timeout)
	defer cancel()

	var catalogDesc strings.Builder
	allowed := make(map[string]struct{}, len(catalog))
	for _, c := range catalog {
		allowed[c.ID] = struct{}{}
		catalogDesc.WriteString(fmt.Sprintf("- %s (%s)\n", c.ID, c.Name))
	}

	sysPrompt := "Ekstrak Task DNA dalam JSON valid tanpa markdown. Pilih competencyId HANYA dari katalog. Schema: {\"requirements\":[{\"competencyId\":string,\"level\":1|2|3,\"quote\":string}],\"effortSize\":\"S\"|\"M\"|\"L\"|\"XL\",\"complexity\":0|1|2|3}."
	userPrompt := fmt.Sprintf("Katalog:\n%s\nJudul: %s\nDeskripsi: %s", catalogDesc.String(), title, description)

	samples := make([]llmSampleResponse, SamplesCount)
	g, gCtx := errgroup.WithContext(ctx)
	for i := 0; i < SamplesCount; i++ {
		idx := i
		g.Go(func() error {
			res, err := a.callOneSample(gCtx, sysPrompt, userPrompt)
			if err != nil {
				return err
			}
			samples[idx] = res
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return task.TaskDNA{}, err
	}

	return aggregateSamples(samples, allowed, a.model), nil
}

func (a *HybridTaskDNAnalyzer) callOneSample(ctx context.Context, sysPrompt, userPrompt string) (llmSampleResponse, error) {
	body := map[string]any{
		"model":       a.model,
		"temperature": 0.7,
		"response_format": map[string]string{
			"type": "json_object",
		},
		"messages": []map[string]string{
			{"role": "system", "content": sysPrompt},
			{"role": "user", "content": userPrompt},
		},
	}
	raw, _ := json.Marshal(body)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.providerURL+"/chat/completions", bytes.NewReader(raw))
	if err != nil {
		return llmSampleResponse{}, err
	}
	req.Header.Set("Authorization", "Bearer "+a.apiKey)
	req.Header.Set("Content-Type", "application/json")

	resp, err := a.client.Do(req)
	if err != nil {
		return llmSampleResponse{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return llmSampleResponse{}, fmt.Errorf("ai status %d", resp.StatusCode)
	}

	var envelope struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&envelope); err != nil {
		return llmSampleResponse{}, err
	}
	if len(envelope.Choices) == 0 {
		return llmSampleResponse{}, fmt.Errorf("empty ai choices")
	}
	var parsed llmSampleResponse
	if err := json.Unmarshal([]byte(envelope.Choices[0].Message.Content), &parsed); err != nil {
		return llmSampleResponse{}, err
	}
	return parsed, nil
}

func aggregateSamples(samples []llmSampleResponse, allowed map[string]struct{}, model string) task.TaskDNA {
	type reqAgg struct {
		count  int
		levels []int
		quote  string
	}
	byID := make(map[string]*reqAgg)
	effortCounts := map[string]int{}
	minC, maxC, sumC := 3, 0, 0

	for _, s := range samples {
		seenInSample := map[string]bool{}
		for _, r := range s.Requirements {
			if _, ok := allowed[r.CompetencyID]; !ok || seenInSample[r.CompetencyID] {
				continue
			}
			seenInSample[r.CompetencyID] = true
			agg, exists := byID[r.CompetencyID]
			if !exists {
				agg = &reqAgg{}
				byID[r.CompetencyID] = agg
			}
			agg.count++
			lvl := r.Level
			if lvl < 1 {
				lvl = 1
			}
			if lvl > 3 {
				lvl = 3
			}
			agg.levels = append(agg.levels, lvl)
			if agg.quote == "" && r.Quote != "" {
				agg.quote = r.Quote
			}
		}
		effortCounts[s.EffortSize]++
		c := s.Complexity
		if c < 0 {
			c = 0
		}
		if c > 3 {
			c = 3
		}
		if c < minC {
			minC = c
		}
		if c > maxC {
			maxC = c
		}
		sumC += c
	}

	reqs := make([]task.Requirement, 0, len(byID))
	for id, agg := range byID {
		sort.Ints(agg.levels)
		medianLvl := member.Level(agg.levels[len(agg.levels)/2])
		reqs = append(reqs, task.Requirement{
			CompetencyID: id,
			Level:        medianLvl,
			P:            engine.Round2(float64(agg.count) / float64(len(samples))),
			Quote:        agg.quote,
		})
	}
	sort.SliceStable(reqs, func(i, j int) bool {
		if reqs[i].P != reqs[j].P {
			return reqs[i].P > reqs[j].P
		}
		return reqs[i].CompetencyID < reqs[j].CompetencyID
	})
	if len(reqs) > 5 {
		reqs = reqs[:5]
	}

	bestSize, bestCount := "M", 0
	for k, v := range effortCounts {
		if task.EffortSize(k).IsValid() && v > bestCount {
			bestSize = k
			bestCount = v
		}
	}
	hoursMap := map[string]float64{"S": 3, "M": 6, "L": 12, "XL": 20}
	return task.TaskDNA{
		Requirements:     reqs,
		EffortSize:       task.EffortSize(bestSize),
		EffortP:          engine.Round2(float64(bestCount) / float64(len(samples))),
		EffortHours:      hoursMap[bestSize],
		Complexity:       member.Level(sumC / len(samples)),
		ComplexitySpread: maxC - minC,
		Dependencies:     []task.Dependency{},
		Model:            model,
		Prompt:           PromptVersion,
		Confirmed:        false,
	}
}
