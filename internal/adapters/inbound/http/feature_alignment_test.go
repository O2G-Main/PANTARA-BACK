package httpadapter_test

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Orang2-BU/pantara-back/internal/seeddata"
)

func TestCSRFCookieAndTeamDivisionScopes(t *testing.T) {
	env := newTestEnv(t, true)

	rCSRF, bCSRF := env.do("GET", "/api/v1/auth/csrf", "", nil, nil)
	if rCSRF.StatusCode != http.StatusOK || !strings.Contains(string(bCSRF), `"csrfToken"`) {
		t.Fatalf("GET /auth/csrf failed: %d %s", rCSRF.StatusCode, string(bCSRF))
	}

	adminTok, _, _, _ := env.login("krisna@pantara.id", seeddata.DemoPassword)
	mgrTok, _, _, _ := env.login("manajer@pantara.id", seeddata.DemoPassword)
	hrTok, _, _, _ := env.login("hr@pantara.id", seeddata.DemoPassword)
	bimaTok, _, _, _ := env.login("bima@pantara.id", seeddata.DemoPassword)

	// Manager bootstrap includes new contract fields & strictly scopes to Teknis division
	rBoot, bBoot := env.do("GET", "/api/v1/workspace/bootstrap", mgrTok, nil, nil)
	if rBoot.StatusCode != http.StatusOK {
		t.Fatalf("manager bootstrap failed: %d %s", rBoot.StatusCode, string(bBoot))
	}
	var boot struct {
		ManagementScopes []struct {
			Division     string `json:"division"`
			ManagerEmail string `json:"managerEmail"`
		} `json:"managementScopes"`
		Teams []struct {
			ID       string `json:"id"`
			Division string `json:"division"`
			Name     string `json:"name"`
		} `json:"teams"`
		Divisions []string `json:"divisions"`
		Members   []struct {
			ID       string `json:"id"`
			Division string `json:"division"`
		} `json:"members"`
		ResolutionPlans []any `json:"resolutionPlans"`
	}
	if err := json.Unmarshal(bBoot, &boot); err != nil {
		t.Fatalf("decode bootstrap: %v", err)
	}
	if len(boot.ManagementScopes) == 0 || boot.ManagementScopes[0].Division != "Teknis" {
		t.Fatalf("expected Teknis managementScope for manager, got %+v", boot.ManagementScopes)
	}
	if len(boot.Teams) == 0 || boot.ResolutionPlans == nil {
		t.Fatalf("expected teams & non-nil resolutionPlans in bootstrap")
	}
	for _, m := range boot.Members {
		if m.Division != "Teknis" {
			t.Fatalf("manager bootstrap leaked non-Teknis member %+v", m)
		}
	}

	// Non-HR cannot assign division managers; HR cannot double-assign same manager across two divisions
	if rForb, _ := env.do("PUT", "/api/v1/hr/division-managers", mgrTok, nil, map[string]any{
		"division": "Desain", "managerEmail": "manajer@pantara.id",
	}); rForb.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for manager PUT /hr/division-managers, got %d", rForb.StatusCode)
	}
	if rDupMgr, _ := env.do("PUT", "/api/v1/hr/division-managers", hrTok, nil, map[string]any{
		"division": "Desain", "managerEmail": "manajer@pantara.id",
	}); rDupMgr.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409 assigning same manager to second division, got %d", rDupMgr.StatusCode)
	}

	// Teams CRUD + manager scope enforcement
	if rForbMem, _ := env.do("POST", "/api/v1/teams", bimaTok, nil, map[string]any{
		"division": "Teknis", "name": "Platform",
	}); rForbMem.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for member POST /teams, got %d", rForbMem.StatusCode)
	}
	if rCrossTeam, _ := env.do("POST", "/api/v1/teams", mgrTok, nil, map[string]any{
		"division": "Desain", "name": "Brand",
	}); rCrossTeam.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 creating team in another division, got %d", rCrossTeam.StatusCode)
	}
	rTeam, bTeam := env.do("POST", "/api/v1/teams", mgrTok, nil, map[string]any{
		"division": "Teknis", "name": "Platform API",
	})
	if rTeam.StatusCode != http.StatusOK || !strings.Contains(string(bTeam), `"Platform API"`) {
		t.Fatalf("POST /teams failed: %d %s", rTeam.StatusCode, string(bTeam))
	}
	if rCrossPlace, _ := env.do("POST", "/api/v1/teams/members", mgrTok, nil, map[string]any{
		"ids": []string{"hana"}, "division": "Teknis", "team": "Platform API",
	}); rCrossPlace.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 placing non-Teknis member by Teknis manager, got %d", rCrossPlace.StatusCode)
	}
	if rPlaceOK, bPlaceOK := env.do("POST", "/api/v1/teams/members", adminTok, nil, map[string]any{
		"ids": []string{"bima"}, "division": "Teknis", "team": "Platform API",
	}); rPlaceOK.StatusCode != http.StatusOK || !strings.Contains(string(bPlaceOK), `"Platform API"`) {
		t.Fatalf("POST /teams/members failed: %d %s", rPlaceOK.StatusCode, string(bPlaceOK))
	}
	// Move bima back to Backend cleanly
	_, _ = env.do("POST", "/api/v1/teams/members", mgrTok, nil, map[string]any{
		"ids": []string{"bima"}, "division": "Teknis", "team": "Backend",
	})
}

func TestVersionedTaskDNAExplanationsAndReviewWorkflow(t *testing.T) {
	env := newTestEnv(t, true)
	mgrTok, _, _, _ := env.login("manajer@pantara.id", seeddata.DemoPassword)
	bimaTok, _, _, _ := env.login("bima@pantara.id", seeddata.DemoPassword)

	today := time.Now().UTC().Format("2006-01-02")
	due := time.Now().UTC().AddDate(0, 0, 5).Format("2006-01-02")

	// Create prerequisite task and main task with requiresReview + checklist + startDate
	rDepT, bDepT := env.do("POST", "/api/v1/tasks", mgrTok, nil, map[string]any{
		"projectId":   "klinik",
		"title":       "Skema Database OAuth2",
		"description": "Menyiapkan migrasi tabel client dan token OAuth2.",
		"startDate":   today,
		"dueDate":     due,
		"priority":    "normal",
		"draft":       false,
	})
	if rDepT.StatusCode != http.StatusCreated {
		t.Fatalf("create dep task failed: %d %s", rDepT.StatusCode, string(bDepT))
	}
	var depTask struct {
		Task struct {
			ID string `json:"id"`
		} `json:"task"`
	}
	_ = json.Unmarshal(bDepT, &depTask)

	rMainT, bMainT := env.do("POST", "/api/v1/tasks", mgrTok, nil, map[string]any{
		"projectId":      "klinik",
		"title":          "Implementasi Token Refresh Gateway",
		"description":    "Bangun endpoint refresh token OAuth2 dengan rotasi aman.",
		"startDate":      today,
		"dueDate":        due,
		"priority":       "tinggi",
		"requiresReview": true,
		"checklist": []map[string]any{
			{"id": "step-1", "text": "Tulis unit test rotasi token", "done": false},
		},
		"draft": false,
	})
	if rMainT.StatusCode != http.StatusCreated {
		t.Fatalf("create main task failed: %d %s", rMainT.StatusCode, string(bMainT))
	}
	var mainTask struct {
		Task struct {
			ID string `json:"id"`
		} `json:"task"`
	}
	_ = json.Unmarshal(bMainT, &mainTask)
	taskID := mainTask.Task.ID

	// Analyze DNA -> versioned contract
	rDNA, bDNA := env.do("POST", "/api/v1/tasks/"+taskID+"/analyze-dna", mgrTok, nil, nil)
	if rDNA.StatusCode != http.StatusOK {
		t.Fatalf("analyze-dna failed: %d %s", rDNA.StatusCode, string(bDNA))
	}
	var dna struct {
		Version    int    `json:"version"`
		Status     string `json:"status"`
		Complexity int    `json:"complexity"`
		EffortSize string `json:"effortSize"`
	}
	_ = json.Unmarshal(bDNA, &dna)
	if dna.Version < 1 || dna.Status == "" {
		t.Fatalf("expected versioned ApiTaskDNA, got %s", string(bDNA))
	}

	// Confirm validation: stale version -> 409, self-dependency -> 400
	if rStale, _ := env.do("PUT", "/api/v1/tasks/"+taskID+"/confirm-dna", mgrTok, nil, map[string]any{
		"version":      dna.Version + 99,
		"requirements": []map[string]any{{"competencyId": "oauth2", "level": 2}},
		"complexity":   2,
		"effortSize":   "M",
		"dependencies": []any{},
	}); rStale.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409 stale DNA version, got %d", rStale.StatusCode)
	}
	if rSelfDep, _ := env.do("PUT", "/api/v1/tasks/"+taskID+"/confirm-dna", mgrTok, nil, map[string]any{
		"version":      dna.Version,
		"requirements": []map[string]any{{"competencyId": "oauth2", "level": 2}},
		"complexity":   2,
		"effortSize":   "M",
		"dependencies": []map[string]any{{"taskId": taskID}},
	}); rSelfDep.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 self-dependency, got %d", rSelfDep.StatusCode)
	}

	// Confirm valid DNA with dependency on depTask
	rConf, bConf := env.do("PUT", "/api/v1/tasks/"+taskID+"/confirm-dna", mgrTok, nil, map[string]any{
		"version":      dna.Version,
		"requirements": []map[string]any{{"competencyId": "oauth2", "level": 2}},
		"complexity":   2,
		"effortSize":   "S",
		"dependencies": []map[string]any{{"taskId": depTask.Task.ID}},
	})
	if rConf.StatusCode != http.StatusOK || !strings.Contains(string(bConf), `"confirmed":true`) {
		t.Fatalf("confirm-dna failed: %d %s", rConf.StatusCode, string(bConf))
	}

	// Detect dependency cycle: setting depTask -> taskID must return 400
	rDepDNA, bDepDNA := env.do("POST", "/api/v1/tasks/"+depTask.Task.ID+"/analyze-dna", mgrTok, nil, nil)
	if rDepDNA.StatusCode != http.StatusOK {
		t.Fatalf("analyze dep task failed: %d", rDepDNA.StatusCode)
	}
	var depDNA struct {
		Version int `json:"version"`
	}
	_ = json.Unmarshal(bDepDNA, &depDNA)
	if rCycle, _ := env.do("PUT", "/api/v1/tasks/"+depTask.Task.ID+"/confirm-dna", mgrTok, nil, map[string]any{
		"version":      depDNA.Version,
		"requirements": []map[string]any{{"competencyId": "sql", "level": 1}},
		"complexity":   1,
		"effortSize":   "S",
		"dependencies": []map[string]any{{"taskId": taskID}},
	}); rCycle.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 dependency cycle, got %d", rCycle.StatusCode)
	}

	// Candidates + Candidate explanations endpoint
	rCand, bCand := env.do("GET", "/api/v1/tasks/"+taskID+"/candidates?preset=seimbang", mgrTok, nil, nil)
	if rCand.StatusCode != http.StatusOK || !strings.Contains(string(bCand), `"schemaVersion":1`) {
		t.Fatalf("candidates schemaVersion=1 check failed: %d %s", rCand.StatusCode, string(bCand))
	}
	var candParsed struct {
		RecommendationID string `json:"recommendationId"`
		Overrun          struct {
			Ratio     *float64 `json:"ratio"`
			N         *int     `json:"n"`
			Estimated *bool    `json:"estimated"`
		} `json:"overrun"`
	}
	if err := json.Unmarshal(bCand, &candParsed); err != nil {
		t.Fatalf("decode candidates: %v", err)
	}
	// Frontend menolak seluruh respons kandidat bila overrun bukan {ratio, n, estimated}.
	if o := candParsed.Overrun; o.Ratio == nil || *o.Ratio < 1 || o.N == nil || o.Estimated == nil {
		t.Fatalf("candidates overrun must be {ratio, n, estimated}, got %s", string(bCand))
	}
	// Ringkasan AI belum didukung, jadi field opsional ini tidak dikirim agar banner gagal tidak tampil.
	if strings.Contains(string(bCand), `"explanations"`) {
		t.Fatalf("candidates must omit explanations while unsupported, got %s", string(bCand))
	}
	rExp, bExp := env.do("GET", "/api/v1/tasks/"+taskID+"/candidates/explanations?recommendationId="+candParsed.RecommendationID, mgrTok, nil, nil)
	if rExp.StatusCode != http.StatusOK || !strings.Contains(string(bExp), `"explanations"`) {
		t.Fatalf("candidates explanations failed: %d %s", rExp.StatusCode, string(bExp))
	}

	// Assign Bima -> Bima accepts
	if rAsg, bAsg := env.do("POST", "/api/v1/tasks/"+taskID+"/assign", mgrTok, nil, map[string]any{
		"assignments": []map[string]any{{"memberId": "bima", "hours": 3}},
		"preset":      "seimbang",
	}); rAsg.StatusCode != http.StatusOK {
		t.Fatalf("assign bima failed: %d %s", rAsg.StatusCode, string(bAsg))
	}
	if rAcc, _ := env.do("POST", "/api/v1/saya/tasks/"+taskID+"/respond", bimaTok, nil, map[string]any{"accept": true}); rAcc.StatusCode != http.StatusOK {
		t.Fatalf("bima accept failed: %d", rAcc.StatusCode)
	}

	// Disallowed field in execution-data -> 400
	if rBadExec, _ := env.do("PATCH", "/api/v1/tasks/"+taskID+"/execution-data", bimaTok, nil, map[string]any{
		"dueDate": due,
	}); rBadExec.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 on forbidden field in execution-data, got %d", rBadExec.StatusCode)
	}

	// Moving to done BEFORE checklist complete -> 400
	if rEarlyDone, _ := env.do("PATCH", "/api/v1/tasks/"+taskID+"/workflow", bimaTok, nil, map[string]any{
		"stage": "done", "actualHours": 3.0,
	}); rEarlyDone.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 completing task with incomplete checklist, got %d", rEarlyDone.StatusCode)
	}

	// Complete checklist via execution-data -> transition done routes to "review" stage
	if rExec, bExec := env.do("PATCH", "/api/v1/tasks/"+taskID+"/execution-data", bimaTok, nil, map[string]any{
		"checklist":  []map[string]any{{"id": "step-1", "text": "Tulis unit test rotasi token", "done": true}},
		"resultNote": "Sudah diuji lokal dan hijau.",
	}); rExec.StatusCode != http.StatusOK || !strings.Contains(string(bExec), `"done":true`) {
		t.Fatalf("PATCH execution-data failed: %d %s", rExec.StatusCode, string(bExec))
	}

	rRevStage, bRevStage := env.do("PATCH", "/api/v1/tasks/"+taskID+"/workflow", bimaTok, nil, map[string]any{
		"stage": "done", "actualHours": 3.0,
	})
	if rRevStage.StatusCode != http.StatusOK || !strings.Contains(string(bRevStage), `"workStage":"review"`) {
		t.Fatalf("expected requiresReview=true to transition into review stage: %d %s", rRevStage.StatusCode, string(bRevStage))
	}

	// Member cannot approve their own work in review; Manager rejects once, Bima resubmits, Manager approves -> selesai
	if rSelfRev, _ := env.do("POST", "/api/v1/tasks/"+taskID+"/review-work", bimaTok, nil, map[string]any{
		"approve": true,
	}); rSelfRev.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for member calling review-work, got %d", rSelfRev.StatusCode)
	}
	rRejWork, bRejWork := env.do("POST", "/api/v1/tasks/"+taskID+"/review-work", mgrTok, nil, map[string]any{
		"approve": false, "note": "Tolong tambahkan skenario token expired.",
	})
	if rRejWork.StatusCode != http.StatusOK || !strings.Contains(string(bRejWork), `"workStage":"doing"`) {
		t.Fatalf("expected reject review-work to return stage=doing: %d %s", rRejWork.StatusCode, string(bRejWork))
	}

	_, _ = env.do("PATCH", "/api/v1/tasks/"+taskID+"/workflow", bimaTok, nil, map[string]any{
		"stage": "done", "actualHours": 3.2,
	})
	rAppWork, bAppWork := env.do("POST", "/api/v1/tasks/"+taskID+"/review-work", mgrTok, nil, map[string]any{
		"approve": true, "note": "Bagus dan lengkap.",
	})
	if rAppWork.StatusCode != http.StatusOK || !strings.Contains(string(bAppWork), `"status":"selesai"`) {
		t.Fatalf("expected approve review-work to complete task: %d %s", rAppWork.StatusCode, string(bAppWork))
	}
}

func TestCanvasValidationAndOptimisticConcurrency(t *testing.T) {
	env := newTestEnv(t, true)
	mgrTok, _, _, _ := env.login("manajer@pantara.id", seeddata.DemoPassword)
	hrTok, _, _, _ := env.login("hr@pantara.id", seeddata.DemoPassword)

	// HR can read canvas (canEdit=false), cannot write
	rHRGet, bHRGet := env.do("GET", "/api/v1/projects/klinik/canvas", hrTok, nil, nil)
	if rHRGet.StatusCode != http.StatusOK || !strings.Contains(string(bHRGet), `"canEdit":false`) {
		t.Fatalf("expected HR GET canvas canEdit=false: %d %s", rHRGet.StatusCode, string(bHRGet))
	}
	if rHRPut, _ := env.do("PUT", "/api/v1/projects/klinik/canvas", hrTok, nil, map[string]any{
		"schemaVersion": 1, "revision": 0, "elements": []any{},
	}); rHRPut.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for HR PUT canvas, got %d", rHRPut.StatusCode)
	}

	// Reject SVG data URL image & unknown field
	svgURI := "data:image/svg+xml;base64," + base64.StdEncoding.EncodeToString([]byte(`<svg/>`))
	if rBadImg, _ := env.do("PUT", "/api/v1/projects/klinik/canvas", mgrTok, nil, map[string]any{
		"schemaVersion": 1,
		"revision":      0,
		"elements": []map[string]any{
			{"id": "img-1", "kind": "image", "x": 10, "y": 10, "width": 100, "height": 100, "src": svgURI},
		},
	}); rBadImg.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 on unsafe SVG data URL in canvas, got %d", rBadImg.StatusCode)
	}

	// Valid save increments revision cleanly; concurrent stale save gets 409 conflict
	png1x1 := "data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII="
	var wg sync.WaitGroup
	results := make(chan int, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r, _ := env.do("PUT", "/api/v1/projects/klinik/canvas", mgrTok, nil, map[string]any{
				"schemaVersion": 1,
				"revision":      0,
				"elements": []map[string]any{
					{"id": "rect-1", "kind": "rectangle", "x": 20, "y": 30, "width": 120, "height": 60, "rotation": 0, "lineWidth": 2, "color": "#112233", "fill": "transparent"},
					{"id": "img-ok", "kind": "image", "x": 160, "y": 30, "width": 50, "height": 50, "rotation": 0, "lineWidth": 1, "color": "#112233", "fill": "transparent", "src": png1x1},
				},
			})
			results <- r.StatusCode
		}()
	}
	wg.Wait()
	close(results)

	okCount, conflictCount := 0, 0
	for code := range results {
		switch code {
		case http.StatusOK:
			okCount++
		case http.StatusConflict:
			conflictCount++
		default:
			t.Fatalf("unexpected concurrent canvas save status: %d", code)
		}
	}
	if okCount != 1 || conflictCount != 1 {
		t.Fatalf("expected exact 1x200 + 1x409 on concurrent revision=0 canvas saves, got ok=%d conflict=%d", okCount, conflictCount)
	}
}

func TestResolutionLifecycleSplitAndSupport(t *testing.T) {
	env := newTestEnv(t, true)
	mgrTok, _, _, _ := env.login("manajer@pantara.id", seeddata.DemoPassword)
	bimaTok, _, _, _ := env.login("bima@pantara.id", seeddata.DemoPassword)

	today := time.Now().UTC().Format("2006-01-02")
	due := time.Now().UTC().AddDate(0, 0, 7).Format("2006-01-02")

	// Create and assign a Teknis task to Ayu so Manager can test Split & Support resolutions cleanly
	rCreate, bCreate := env.do("POST", "/api/v1/tasks", mgrTok, nil, map[string]any{
		"projectId":   "klinik",
		"title":       "Refaktor Layanan Antrean Resep",
		"description": "Pecah modul antrean dan optimalkan indeks database.",
		"startDate":   today,
		"dueDate":     due,
		"priority":    "tinggi",
		"draft":       false,
	})
	if rCreate.StatusCode != http.StatusCreated {
		t.Fatalf("create resolution task failed: %d %s", rCreate.StatusCode, string(bCreate))
	}
	var created struct {
		Task struct {
			ID string `json:"id"`
		} `json:"task"`
	}
	_ = json.Unmarshal(bCreate, &created)
	taskID := created.Task.ID

	_, _ = env.do("PUT", "/api/v1/tasks/"+taskID+"/confirm-dna", mgrTok, nil, map[string]any{
		"requirements": []map[string]any{{"competencyId": "backend-api", "level": 2}},
		"complexity":   3, "effortSize": "M", "dependencies": []any{},
	})
	_, _ = env.do("POST", "/api/v1/tasks/"+taskID+"/assign", mgrTok, nil, map[string]any{
		"assignments": []map[string]any{{"memberId": "ayu", "hours": 6}},
		"preset":      "seimbang",
	})

	// 1. Support flow: Preview -> Save -> Request -> Participant Answer -> Apply (idempotent) -> CompleteSupport
	supportInput := map[string]any{
		"taskId":   taskID,
		"strategy": "support",
		"reason":   "Beban kerja perlu bantuan endpoint dokumentasi.",
		"changes":  []any{},
		"support": map[string]any{
			"memberId": "bima",
			"hours":    2,
			"note":     "Bantu menyiapkan kontrak OpenAPI dan uji integrasi.",
		},
	}
	rPrev, bPrev := env.do("POST", "/api/v1/resolutions/preview", mgrTok, nil, map[string]any{"input": supportInput})
	if rPrev.StatusCode != http.StatusOK {
		t.Fatalf("resolution preview failed: %d %s", rPrev.StatusCode, string(bPrev))
	}
	var prevParsed struct {
		Revision string   `json:"revision"`
		Blockers []string `json:"blockers"`
	}
	_ = json.Unmarshal(bPrev, &prevParsed)
	if len(prevParsed.Blockers) > 0 {
		t.Fatalf("unexpected preview blockers: %+v", prevParsed.Blockers)
	}

	rSave, bSave := env.do("POST", "/api/v1/resolutions", mgrTok, nil, map[string]any{"id": "plan-sup-1", "input": supportInput})
	if rSave.StatusCode != http.StatusOK {
		t.Fatalf("save resolution failed: %d %s", rSave.StatusCode, string(bSave))
	}
	rReq, _ := env.do("POST", "/api/v1/resolutions/plan-sup-1/request", mgrTok, nil, nil)
	if rReq.StatusCode != http.StatusOK {
		t.Fatalf("request resolution approval failed: %d", rReq.StatusCode)
	}
	// Supporter Bima answers approval
	rAns, bAns := env.do("POST", "/api/v1/resolutions/plan-sup-1/answer", bimaTok, nil, map[string]any{
		"accept": true, "note": "Siap bantu integrasi API.",
	})
	if rAns.StatusCode != http.StatusOK || !strings.Contains(string(bAns), `"status":"ready"`) {
		t.Fatalf("answer resolution failed: %d %s", rAns.StatusCode, string(bAns))
	}
	rExp, bExp := env.do("POST", "/api/v1/resolutions/plan-sup-1/explanation", mgrTok, nil, map[string]any{
		"revision": prevParsed.Revision,
	})
	if rExp.StatusCode != http.StatusOK || !strings.Contains(string(bExp), `"status"`) {
		t.Fatalf("explanation failed: %d %s", rExp.StatusCode, string(bExp))
	}
	// Apply with idempotent key twice
	rApp1, bApp1 := env.do("POST", "/api/v1/resolutions/plan-sup-1/apply", mgrTok, nil, map[string]any{"key": "commit-sup-1"})
	if rApp1.StatusCode != http.StatusOK || !strings.Contains(string(bApp1), `"status":"applied"`) {
		t.Fatalf("apply resolution failed: %d %s", rApp1.StatusCode, string(bApp1))
	}
	rApp2, _ := env.do("POST", "/api/v1/resolutions/plan-sup-1/apply", mgrTok, nil, map[string]any{"key": "commit-sup-1"})
	if rApp2.StatusCode != http.StatusOK {
		t.Fatalf("idempotent re-apply expected 200, got %d", rApp2.StatusCode)
	}
	// Supporter completes support
	rSupDone, bSupDone := env.do("POST", "/api/v1/tasks/"+taskID+"/support-complete", bimaTok, nil, nil)
	if rSupDone.StatusCode != http.StatusOK || !strings.Contains(string(bSupDone), `"completedAt"`) {
		t.Fatalf("support-complete failed: %d %s", rSupDone.StatusCode, string(bSupDone))
	}

	// 2. Split flow: container task auto-completes once all split children finish
	rSplitBase, bSplitBase := env.do("POST", "/api/v1/tasks", mgrTok, nil, map[string]any{
		"projectId": "klinik", "title": "Sinkronisasi Modul BPJS", "description": "Integrasi dua tahap layanan BPJS.",
		"startDate": today, "dueDate": due, "priority": "normal", "draft": false,
	})
	var splitBase struct {
		Task struct {
			ID string `json:"id"`
		} `json:"task"`
	}
	_ = json.Unmarshal(bSplitBase, &splitBase)
	if rSplitBase.StatusCode != http.StatusCreated {
		t.Fatalf("create split base task failed: %d", rSplitBase.StatusCode)
	}
	splitID := splitBase.Task.ID
	_, _ = env.do("PUT", "/api/v1/tasks/"+splitID+"/confirm-dna", mgrTok, nil, map[string]any{
		"requirements": []map[string]any{{"competencyId": "backend-api", "level": 1}},
		"complexity":   2, "effortSize": "M", "dependencies": []any{},
	})
	_, _ = env.do("POST", "/api/v1/tasks/"+splitID+"/assign", mgrTok, nil, map[string]any{
		"assignments": []map[string]any{{"memberId": "bima", "hours": 6}}, "preset": "seimbang",
	})

	childID1 := splitID + "-A"
	childID2 := splitID + "-B"
	splitInput := map[string]any{
		"taskId":   splitID,
		"strategy": "split",
		"reason":   "Bagi modul agar selesai lebih cepat dan fokus.",
		"changes":  []any{},
		"parts": []map[string]any{
			{
				"id":           childID1,
				"title":        "Submodul Autentikasi BPJS",
				"description":  "Implementasi klien token BPJS.",
				"hours":        3,
				"memberId":     "bima",
				"startDate":    today,
				"dueDate":      due,
				"dueTime":      "17:00",
				"requirements": []map[string]any{{"competencyId": "backend-api", "level": 1}},
				"checklist":    []string{},
				"confirmed":    true,
			},
			{
				"id":           childID2,
				"title":        "Submodul Sinkronisasi Klaim BPJS",
				"description":  "Implementasi sinkronisasi antrean klaim BPJS.",
				"hours":        3,
				"memberId":     "bima",
				"startDate":    today,
				"dueDate":      due,
				"dueTime":      "17:00",
				"requirements": []map[string]any{{"competencyId": "backend-api", "level": 1}},
				"checklist":    []string{},
				"confirmed":    true,
			},
		},
	}
	if rSaveSplit, bSaveSplit := env.do("POST", "/api/v1/resolutions", mgrTok, nil, map[string]any{
		"id": "plan-split-1", "input": splitInput,
	}); rSaveSplit.StatusCode != http.StatusOK {
		t.Fatalf("save split plan failed: %d %s", rSaveSplit.StatusCode, string(bSaveSplit))
	}
	if rReqSplit, bReqSplit := env.do("POST", "/api/v1/resolutions/plan-split-1/request", mgrTok, nil, nil); rReqSplit.StatusCode != http.StatusOK || !strings.Contains(string(bReqSplit), `"status":"ready"`) {
		t.Fatalf("request split plan expected status=ready: %d %s", rReqSplit.StatusCode, string(bReqSplit))
	}
	if rAppSplit, bAppSplit := env.do("POST", "/api/v1/resolutions/plan-split-1/apply", mgrTok, nil, map[string]any{
		"key": "commit-split-1",
	}); rAppSplit.StatusCode != http.StatusOK || !strings.Contains(string(bAppSplit), `"isContainer":true`) {
		t.Fatalf("apply split plan failed: %d %s", rAppSplit.StatusCode, string(bAppSplit))
	}
	// Completing all child tasks auto-completes parent container!
	if rChild1Done, bChild1Done := env.do("PATCH", "/api/v1/tasks/"+childID1+"/workflow", bimaTok, nil, map[string]any{
		"stage": "done", "actualHours": 3.0,
	}); rChild1Done.StatusCode != http.StatusOK {
		t.Fatalf("complete split child 1 failed: %d %s", rChild1Done.StatusCode, string(bChild1Done))
	}
	if rChild2Done, bChild2Done := env.do("PATCH", "/api/v1/tasks/"+childID2+"/workflow", bimaTok, nil, map[string]any{
		"stage": "done", "actualHours": 3.0,
	}); rChild2Done.StatusCode != http.StatusOK {
		t.Fatalf("complete split child 2 failed: %d %s", rChild2Done.StatusCode, string(bChild2Done))
	}
	rParentGet, bParentGet := env.do("GET", "/api/v1/tasks/"+splitID, mgrTok, nil, nil)
	if rParentGet.StatusCode != http.StatusOK || !strings.Contains(string(bParentGet), `"status":"selesai"`) {
		t.Fatalf("expected parent container %s auto-completed after all children done: %d %s", splitID, rParentGet.StatusCode, string(bParentGet))
	}
}
