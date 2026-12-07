package httpadapter_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Orang2-BU/pantara-back/internal/adapters/outbound/security"
	"github.com/Orang2-BU/pantara-back/internal/adapters/outbound/sqlstore"
	"github.com/Orang2-BU/pantara-back/internal/app"
	"github.com/Orang2-BU/pantara-back/internal/config"
	"github.com/Orang2-BU/pantara-back/internal/seeddata"
)

type testEnv struct {
	t         *testing.T
	container *app.Container
	server    *httptest.Server
}

func newTestEnv(t *testing.T, seed bool) *testEnv {
	t.Helper()
	store, err := sqlstore.OpenSQLite(":memory:")
	if err != nil {
		t.Fatalf("open sqlite memory: %v", err)
	}
	if err := store.Migrate(context.Background()); err != nil {
		_ = store.Close()
		t.Fatalf("migrate sqlite: %v", err)
	}
	cfg := config.Config{
		AppEnv:             "test",
		CORSAllowedOrigins: []string{"http://localhost:3000"},
		JWTSecret:          "pantara-unit-test-secret-32-bytes-minimum-key",
		AppBaseURL:         "http://localhost:3000",
		AIModel:            "gpt-4o-mini",
		AITimeout:          5 * time.Second,
	}
	c := app.NewContainer(cfg, store, security.RealClock{}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if seed {
		if _, err := c.SeedIfEmpty(context.Background(), false); err != nil {
			_ = c.Close()
			t.Fatalf("seed arunika: %v", err)
		}
	}
	srv := httptest.NewServer(c.Handler)
	t.Cleanup(func() {
		srv.Close()
		_ = c.Close()
	})
	return &testEnv{t: t, container: c, server: srv}
}

func (e *testEnv) do(method, path, token string, cookies []*http.Cookie, body any) (*http.Response, []byte) {
	e.t.Helper()
	var rdr io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			e.t.Fatalf("marshal body: %v", err)
		}
		rdr = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, e.server.URL+path, rdr)
	if err != nil {
		e.t.Fatalf("new request: %v", err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for _, c := range cookies {
		req.AddCookie(c)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatalf("%s %s failed: %v", method, path, err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp, b
}

func (e *testEnv) login(email, password string) (string, []*http.Cookie, *http.Response, []byte) {
	resp, b := e.do("POST", "/api/v1/auth/login", "", nil, map[string]any{
		"email":      email,
		"password":   password,
		"rememberMe": true,
	})
	if resp.StatusCode != http.StatusOK {
		return "", resp.Cookies(), resp, b
	}
	var parsed struct {
		AccessToken string `json:"accessToken"`
	}
	_ = json.Unmarshal(b, &parsed)
	return parsed.AccessToken, resp.Cookies(), resp, b
}

func TestHealthAndAuthLifecycle(t *testing.T) {
	env := newTestEnv(t, true)

	// 1. Health & readiness
	rH, _ := env.do("GET", "/healthz", "", nil, nil)
	if rH.StatusCode != http.StatusOK {
		t.Fatalf("healthz got %d", rH.StatusCode)
	}
	rR, _ := env.do("GET", "/readyz", "", nil, nil)
	if rR.StatusCode != http.StatusOK {
		t.Fatalf("readyz got %d", rR.StatusCode)
	}

	// 2. Unauthenticated bootstrap must be 401
	rUnauth, _ := env.do("GET", "/api/v1/workspace/bootstrap", "", nil, nil)
	if rUnauth.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 for unauthenticated bootstrap, got %d", rUnauth.StatusCode)
	}

	// 3. Login + HttpOnly Cookie auth
	tok, cookies, resp, _ := env.login("krisna@pantara.id", seeddata.DemoPassword)
	if resp.StatusCode != http.StatusOK || tok == "" || len(cookies) < 2 {
		t.Fatalf("expected login 200 with token + 2 HttpOnly cookies, got %d, cookies=%d", resp.StatusCode, len(cookies))
	}
	for _, c := range cookies {
		if !c.HttpOnly {
			t.Fatalf("cookie %s must be HttpOnly", c.Name)
		}
	}

	// Cookie auth works on /auth/me without Bearer header
	rMe, _ := env.do("GET", "/api/v1/auth/me", "", cookies, nil)
	if rMe.StatusCode != http.StatusOK {
		t.Fatalf("cookie /auth/me failed: %d", rMe.StatusCode)
	}

	// 4. Refresh rotation revokes previous refresh token
	rRef1, bRef1 := env.do("POST", "/api/v1/auth/refresh", "", cookies, nil)
	if rRef1.StatusCode != http.StatusOK {
		t.Fatalf("refresh 1 failed: %d %s", rRef1.StatusCode, string(bRef1))
	}
	// Reusing old refresh cookie must fail 401!
	rRefOld, _ := env.do("POST", "/api/v1/auth/refresh", "", cookies, nil)
	if rRefOld.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected reused refresh cookie 401, got %d", rRefOld.StatusCode)
	}

	// 5. Logout-all immediately revokes prior access JWTs via session_version bump
	rOutAll, _ := env.do("POST", "/api/v1/auth/logout-all", tok, nil, nil)
	if rOutAll.StatusCode != http.StatusOK {
		t.Fatalf("logout-all failed: %d", rOutAll.StatusCode)
	}
	rStale, _ := env.do("GET", "/api/v1/auth/me", tok, nil, nil)
	if rStale.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected old JWT to be invalidated immediately after logout-all, got %d", rStale.StatusCode)
	}

	// 6. Lockout after 5 failed attempts -> 1..4 are 401, 5th locks account with 423 Locked
	for i := 0; i < 4; i++ {
		_, _, rFail, _ := env.login("manajer@pantara.id", "wrong-password-123")
		if rFail.StatusCode != http.StatusUnauthorized {
			t.Fatalf("attempt %d expected 401, got %d", i+1, rFail.StatusCode)
		}
	}
	_, _, rFifth, _ := env.login("manajer@pantara.id", "wrong-password-123")
	if rFifth.StatusCode != http.StatusLocked {
		t.Fatalf("expected 423 Locked on 5th failed attempt, got %d", rFifth.StatusCode)
	}
	_, _, rLocked, _ := env.login("manajer@pantara.id", seeddata.DemoPassword)
	if rLocked.StatusCode != http.StatusLocked {
		t.Fatalf("expected 423 Locked even with valid password while locked, got %d", rLocked.StatusCode)
	}
}

func TestRBACAndCrossTenantIsolation(t *testing.T) {
	env := newTestEnv(t, true)

	adminTok, _, _, _ := env.login("krisna@pantara.id", seeddata.DemoPassword)
	mgrTok, _, _, _ := env.login("manajer@pantara.id", seeddata.DemoPassword)
	bimaTok, _, _, _ := env.login("bima@pantara.id", seeddata.DemoPassword)

	// 1. Register completely isolated Tenant B org
	rReg, bReg := env.do("POST", "/api/v1/auth/register", "", nil, map[string]any{
		"orgName":  "Studio Nusantara",
		"name":     "Citra Dewi",
		"email":    "citra@nusantara.id",
		"password": "password1234",
	})
	if rReg.StatusCode != http.StatusCreated {
		t.Fatalf("register tenant B failed: %d %s", rReg.StatusCode, string(bReg))
	}
	var regParsed struct {
		AccessToken string `json:"accessToken"`
	}
	_ = json.Unmarshal(bReg, &regParsed)
	tenantBTok := regParsed.AccessToken

	// Tenant B cannot see Tenant A's TGS-0142 or projects
	rCrossTask, _ := env.do("GET", "/api/v1/tasks/TGS-0142", tenantBTok, nil, nil)
	if rCrossTask.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 cross-tenant task access, got %d", rCrossTask.StatusCode)
	}

	// 2. Anggota RBAC restrictions
	for _, ep := range []struct{ m, p string }{
		{"GET", "/api/v1/members"},
		{"GET", "/api/v1/report"},
		{"GET", "/api/v1/tasks/TGS-0142"}, // unassigned to Bima
		{"POST", "/api/v1/tasks"},
		{"POST", "/api/v1/projects"},
	} {
		rForb, _ := env.do(ep.m, ep.p, bimaTok, nil, map[string]any{"name": "x"})
		if rForb.StatusCode != http.StatusForbidden {
			t.Fatalf("anggota %s %s expected 403, got %d", ep.m, ep.p, rForb.StatusCode)
		}
	}

	// 3. Manager cannot hit HR-only availability or HR console endpoints, while Admin & Manager share workspace/billing access
	for _, ep := range []struct{ m, p string }{
		{"PUT", "/api/v1/members/bima/availability"},
		{"GET", "/api/v1/hr/settings"},
		{"POST", "/api/v1/hr/divisions"},
		{"GET", "/api/v1/hr/follow-ups"},
	} {
		rForb, _ := env.do(ep.m, ep.p, mgrTok, nil, map[string]any{})
		if rForb.StatusCode != http.StatusForbidden {
			t.Fatalf("manajer %s %s expected 403, got %d", ep.m, ep.p, rForb.StatusCode)
		}
	}
	for _, ep := range []struct{ m, p string }{
		{"GET", "/api/v1/workspace"},
		{"GET", "/api/v1/workspace/billing"},
		{"PATCH", "/api/v1/members/bima/access"},
	} {
		rMgrAdm, bMgrAdm := env.do(ep.m, ep.p, mgrTok, nil, map[string]any{})
		if rMgrAdm.StatusCode != http.StatusOK {
			t.Fatalf("manajer %s %s expected 200, got %d %s", ep.m, ep.p, rMgrAdm.StatusCode, string(bMgrAdm))
		}
	}

	// 3b. Manager can read/update engine settings (e.g. reserveRatio), while Anggota & HR cannot
	rMgrSet, _ := env.do("GET", "/api/v1/workspace/settings", mgrTok, nil, nil)
	if rMgrSet.StatusCode != http.StatusOK {
		t.Fatalf("manajer GET /workspace/settings expected 200, got %d", rMgrSet.StatusCode)
	}
	hrTok, _, _, _ := env.login("hr@pantara.id", seeddata.DemoPassword)
	for _, tok := range []string{bimaTok, hrTok} {
		rSetForb, _ := env.do("GET", "/api/v1/workspace/settings", tok, nil, nil)
		if rSetForb.StatusCode != http.StatusForbidden {
			t.Fatalf("non-manager GET /workspace/settings expected 403, got %d", rSetForb.StatusCode)
		}
	}
	// HR cannot create tasks or hit billing
	for _, ep := range []struct{ m, p string }{
		{"POST", "/api/v1/tasks"},
		{"GET", "/api/v1/workspace/billing"},
	} {
		rHRForb, _ := env.do(ep.m, ep.p, hrTok, nil, map[string]any{})
		if rHRForb.StatusCode != http.StatusForbidden {
			t.Fatalf("hr %s %s expected 403, got %d", ep.m, ep.p, rHRForb.StatusCode)
		}
	}

	// 4. Admin succeeds on /workspace/billing
	rBill, _ := env.do("GET", "/api/v1/workspace/billing", adminTok, nil, nil)
	if rBill.StatusCode != http.StatusOK {
		t.Fatalf("admin billing expected 200, got %d", rBill.StatusCode)
	}
}

func TestFullWorkflowCRUDAndSelfService(t *testing.T) {
	env := newTestEnv(t, true)
	adminTok, _, _, _ := env.login("krisna@pantara.id", seeddata.DemoPassword)
	bimaTok, _, _, _ := env.login("bima@pantara.id", seeddata.DemoPassword)

	// 1. Competencies CRUD
	rC1, bC1 := env.do("POST", "/api/v1/competencies", adminTok, nil, map[string]any{
		"name":     "GraphQL Federation",
		"category": "Backend",
	})
	if rC1.StatusCode != http.StatusCreated {
		t.Fatalf("create competency failed: %d %s", rC1.StatusCode, string(bC1))
	}
	var compCreated struct {
		Competency struct {
			ID string `json:"id"`
		} `json:"competency"`
	}
	_ = json.Unmarshal(bC1, &compCreated)
	rC2, _ := env.do("PATCH", "/api/v1/competencies/"+compCreated.Competency.ID, adminTok, nil, map[string]any{
		"name":     "GraphQL Mesh",
		"category": "Backend",
	})
	if rC2.StatusCode != http.StatusOK {
		t.Fatalf("update competency failed: %d", rC2.StatusCode)
	}
	rC3, _ := env.do("DELETE", "/api/v1/competencies/"+compCreated.Competency.ID, adminTok, nil, nil)
	if rC3.StatusCode != http.StatusOK {
		t.Fatalf("delete competency failed: %d", rC3.StatusCode)
	}

	// 2. Projects CRUD
	dueNextWeek := time.Now().UTC().AddDate(0, 0, 5).Format("2006-01-02")
	rP1, bP1 := env.do("POST", "/api/v1/projects", adminTok, nil, map[string]any{
		"name":    "Portal Finansial",
		"client":  "PT Maju Bersama",
		"dueDate": dueNextWeek,
	})
	if rP1.StatusCode != http.StatusCreated {
		t.Fatalf("create project failed: %d %s", rP1.StatusCode, string(bP1))
	}
	var projCreated struct {
		Project struct {
			ID string `json:"id"`
		} `json:"project"`
	}
	_ = json.Unmarshal(bP1, &projCreated)

	// 3. Create Task + AI Analyze DNA + Confirm DNA + Candidates + Simulate + Assign to Bima
	rT1, bT1 := env.do("POST", "/api/v1/tasks", adminTok, nil, map[string]any{
		"projectId":   projCreated.Project.ID,
		"title":       "Bangun Gateway OAuth2 Backend API",
		"description": "Implementasi endpoint backend API berbasis OAuth2 dengan audit log PostgreSQL.",
		"dueDate":     dueNextWeek,
		"priority":    "tinggi",
		"draft":       false,
	})
	if rT1.StatusCode != http.StatusCreated {
		t.Fatalf("create task failed: %d %s", rT1.StatusCode, string(bT1))
	}
	var taskCreated struct {
		Task struct {
			ID string `json:"id"`
		} `json:"task"`
	}
	_ = json.Unmarshal(bT1, &taskCreated)
	taskID := taskCreated.Task.ID

	rDNA, bDNA := env.do("POST", "/api/v1/tasks/"+taskID+"/analyze-dna", adminTok, nil, nil)
	if rDNA.StatusCode != http.StatusOK {
		t.Fatalf("analyze DNA failed: %d %s", rDNA.StatusCode, string(bDNA))
	}
	var dnaResp struct {
		Version      int `json:"version"`
		Requirements []struct {
			CompetencyID string `json:"competencyId"`
			Level        int    `json:"level"`
		} `json:"requirements"`
		Complexity   int    `json:"complexity"`
		EffortSize   string `json:"effortSize"`
		Dependencies []struct {
			TaskID string `json:"taskId"`
		} `json:"dependencies"`
	}
	_ = json.Unmarshal(bDNA, &dnaResp)

	rConf, bConf := env.do("PUT", "/api/v1/tasks/"+taskID+"/confirm-dna", adminTok, nil, map[string]any{
		"version":      dnaResp.Version,
		"requirements": dnaResp.Requirements,
		"complexity":   3,
		"effortHours":  4,
		"effortSize":   "S",
		"dependencies": []any{},
	})
	if rConf.StatusCode != http.StatusOK {
		t.Fatalf("confirm DNA failed: %d %s", rConf.StatusCode, string(bConf))
	}

	rCand, _ := env.do("GET", "/api/v1/tasks/"+taskID+"/candidates?preset=seimbang", adminTok, nil, nil)
	if rCand.StatusCode != http.StatusOK {
		t.Fatalf("candidates failed: %d", rCand.StatusCode)
	}

	rSim, _ := env.do("POST", "/api/v1/tasks/"+taskID+"/simulate", adminTok, nil, map[string]any{
		"assignments": []map[string]any{{"memberId": "bima", "hours": 4}},
	})
	if rSim.StatusCode != http.StatusOK {
		t.Fatalf("simulate failed: %d", rSim.StatusCode)
	}

	rAsg, bAsg := env.do("POST", "/api/v1/tasks/"+taskID+"/assign", adminTok, nil, map[string]any{
		"assignments": []map[string]any{{"memberId": "bima", "hours": 4}},
		"preset":      "seimbang",
	})
	if rAsg.StatusCode != http.StatusOK {
		t.Fatalf("assign failed: %d %s", rAsg.StatusCode, string(bAsg))
	}

	// 4. Employee /saya sees task, accepts, updates progress, completes!
	rOv, bOv := env.do("GET", "/api/v1/saya/overview", bimaTok, nil, nil)
	if rOv.StatusCode != http.StatusOK || !strings.Contains(string(bOv), taskID) {
		t.Fatalf("bima overview missing new task %s (status=%d)", taskID, rOv.StatusCode)
	}

	rAcc, _ := env.do("POST", "/api/v1/saya/tasks/"+taskID+"/respond", bimaTok, nil, map[string]any{"accept": true})
	if rAcc.StatusCode != http.StatusOK {
		t.Fatalf("bima accept failed: %d", rAcc.StatusCode)
	}

	rDone, bDone := env.do("PATCH", "/api/v1/saya/tasks/"+taskID+"/progress", bimaTok, nil, map[string]any{
		"complete":    true,
		"actualHours": 3.5,
	})
	if rDone.StatusCode != http.StatusOK || !strings.Contains(string(bDone), `"selesai"`) {
		t.Fatalf("bima complete failed: %d %s", rDone.StatusCode, string(bDone))
	}

	// 5. Invite workflow + accept + activate
	rInv, bInv := env.do("POST", "/api/v1/members", adminTok, nil, map[string]any{
		"name":   "Zaki Ramadhan",
		"email":  "zaki@pantara.id",
		"role":   "QA Engineer",
		"access": "anggota",
	})
	if rInv.StatusCode != http.StatusCreated {
		t.Fatalf("invite failed: %d %s", rInv.StatusCode, string(bInv))
	}
	var invResp struct {
		InviteToken string `json:"inviteToken"`
	}
	_ = json.Unmarshal(bInv, &invResp)
	rInsp, _ := env.do("GET", "/api/v1/auth/invitations/"+invResp.InviteToken, "", nil, nil)
	if rInsp.StatusCode != http.StatusOK {
		t.Fatalf("inspect invite failed: %d", rInsp.StatusCode)
	}
	rJoin, _ := env.do("POST", "/api/v1/auth/accept-invite", "", nil, map[string]any{
		"token":    invResp.InviteToken,
		"name":     "Zaki Ramadhan",
		"password": "password1234",
	})
	if rJoin.StatusCode != http.StatusOK {
		t.Fatalf("accept invite failed: %d", rJoin.StatusCode)
	}

	// 6. Decision log append-only & batch allocation checks
	if err := env.container.Store.Ping(context.Background()); err != nil {
		t.Fatalf("ping failed: %v", err)
	}
	rDecs, bDecs := env.do("GET", "/api/v1/decisions", adminTok, nil, nil)
	if rDecs.StatusCode != http.StatusOK || !strings.Contains(string(bDecs), taskID) {
		t.Fatalf("decisions log missing assigned task %s (status=%d)", taskID, rDecs.StatusCode)
	}
	rBatchPrev, bBatchPrev := env.do("GET", "/api/v1/batch/preview?preset=seimbang", adminTok, nil, nil)
	if rBatchPrev.StatusCode != http.StatusOK || !strings.Contains(string(bBatchPrev), "pairs") {
		t.Fatalf("batch preview failed: %d %s", rBatchPrev.StatusCode, string(bBatchPrev))
	}
}

func TestConcurrency1000Users(t *testing.T) {
	env := newTestEnv(t, true)
	adminTok, _, _, _ := env.login("krisna@pantara.id", seeddata.DemoPassword)
	mgrTok, _, _, _ := env.login("manajer@pantara.id", seeddata.DemoPassword)

	// Confirm TGS-0142 TaskDNA first so /candidates and /assign exercise the confirmed workflow cleanly
	rDNA, bDNA := env.do("POST", "/api/v1/tasks/TGS-0142/analyze-dna", adminTok, nil, nil)
	if rDNA.StatusCode != http.StatusOK {
		t.Fatalf("seed analyze DNA failed: %d %s", rDNA.StatusCode, string(bDNA))
	}
	var dnaParsed struct {
		Version      int `json:"version"`
		Requirements []struct {
			CompetencyID string `json:"competencyId"`
			Level        int    `json:"level"`
		} `json:"requirements"`
		Complexity   int    `json:"complexity"`
		EffortSize   string `json:"effortSize"`
		Dependencies []struct {
			TaskID string `json:"taskId"`
		} `json:"dependencies"`
	}
	_ = json.Unmarshal(bDNA, &dnaParsed)
	if len(dnaParsed.Requirements) == 0 {
		dnaParsed.Requirements = []struct {
			CompetencyID string `json:"competencyId"`
			Level        int    `json:"level"`
		}{}
	}
	if len(dnaParsed.Dependencies) == 0 {
		dnaParsed.Dependencies = []struct {
			TaskID string `json:"taskId"`
		}{}
	}
	rConf, bConf := env.do("PUT", "/api/v1/tasks/TGS-0142/confirm-dna", adminTok, nil, dnaParsed)
	if rConf.StatusCode != http.StatusOK {
		t.Fatalf("seed confirm DNA failed: %d %s", rConf.StatusCode, string(bConf))
	}

	// Phase A1: 1000 truly simultaneous in-flight requests directly through the router & backend layers
	const totalReads = 1000
	var inFlight200 atomic.Int32
	var inFlightBad atomic.Int32
	var mu sync.Mutex
	badSamples := make([]string, 0, 5)
	recordBad := func(msg string) {
		inFlightBad.Add(1)
		mu.Lock()
		if len(badSamples) < 5 {
			badSamples = append(badSamples, msg)
		}
		mu.Unlock()
	}
	var wgInFlight sync.WaitGroup
	paths := []string{
		"/api/v1/workspace/bootstrap",
		"/api/v1/tasks",
		"/api/v1/report",
		"/api/v1/tasks/TGS-0142/candidates?preset=seimbang",
	}

	startGate := make(chan struct{})
	for i := 0; i < totalReads; i++ {
		wgInFlight.Add(1)
		go func(idx int) {
			defer wgInFlight.Done()
			<-startGate
			req := httptest.NewRequest("GET", paths[idx%len(paths)], nil)
			req.Header.Set("Authorization", "Bearer "+adminTok)
			rec := httptest.NewRecorder()
			env.container.Handler.ServeHTTP(rec, req)
			if rec.Code == http.StatusOK {
				inFlight200.Add(1)
			} else {
				recordBad(rec.Result().Status + " " + rec.Body.String())
			}
		}(i)
	}
	close(startGate)
	wgInFlight.Wait()
	if inFlight200.Load() != totalReads || inFlightBad.Load() != 0 {
		t.Fatalf("1000 simultaneous in-flight check: ok=%d bad=%d; samples=%v", inFlight200.Load(), inFlightBad.Load(), badSamples)
	}

	// Phase A2: 1000 real HTTP/TCP round-trips via pooled keepalive transport (separate user quota from A1)
	var tcp200 atomic.Int32
	var tcpBad atomic.Int32
	var tcpMu sync.Mutex
	tcpSamples := make([]string, 0, 5)
	var wgTCP sync.WaitGroup
	client := &http.Client{
		Timeout: 30 * time.Second,
		Transport: &http.Transport{
			MaxIdleConns:        100,
			MaxIdleConnsPerHost: 100,
			MaxConnsPerHost:     100,
		},
	}

	for i := 0; i < totalReads; i++ {
		wgTCP.Add(1)
		go func(idx int) {
			defer wgTCP.Done()
			req, _ := http.NewRequest("GET", env.server.URL+paths[idx%len(paths)], nil)
			req.Header.Set("Authorization", "Bearer "+mgrTok)
			resp, err := client.Do(req)
			if err != nil {
				tcpBad.Add(1)
				tcpMu.Lock()
				if len(tcpSamples) < 5 {
					tcpSamples = append(tcpSamples, err.Error())
				}
				tcpMu.Unlock()
				return
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				tcp200.Add(1)
			} else {
				tcpBad.Add(1)
				tcpMu.Lock()
				if len(tcpSamples) < 5 {
					tcpSamples = append(tcpSamples, resp.Status)
				}
				tcpMu.Unlock()
			}
		}(i)
	}
	wgTCP.Wait()
	if tcp200.Load() != totalReads || tcpBad.Load() != 0 {
		t.Fatalf("1000 TCP round-trip stress check: ok=%d bad=%d samples=%v", tcp200.Load(), tcpBad.Load(), tcpSamples)
	}

	// Pick rank-1 recommended candidate dynamically for contested race test
	rCand, bCand := env.do("GET", "/api/v1/tasks/TGS-0142/candidates?preset=seimbang", adminTok, nil, nil)
	if rCand.StatusCode != http.StatusOK {
		t.Fatalf("candidates lookup failed: %d %s", rCand.StatusCode, string(bCand))
	}
	var candParsed struct {
		Candidates []struct {
			Member struct {
				ID string `json:"id"`
			} `json:"member"`
		} `json:"candidates"`
	}
	_ = json.Unmarshal(bCand, &candParsed)
	if len(candParsed.Candidates) == 0 {
		t.Fatalf("expected at least 1 ranked candidate for TGS-0142, body=%s", string(bCand))
	}
	topMemberID := candParsed.Candidates[0].Member.ID

	// Phase B: 50 simultaneous contested POST /assign on open task TGS-0142 -> strictly 1 wins (200), 49 get Conflict (409)
	const assignContenders = 50
	var win200 atomic.Int32
	var conflict409 atomic.Int32
	var errOther atomic.Int32
	var errMu sync.Mutex
	errSamples := make([]string, 0, 3)
	var assignWg sync.WaitGroup
	payload, _ := json.Marshal(map[string]any{
		"assignments": []map[string]any{{"memberId": topMemberID, "hours": 4}},
		"preset":      "seimbang",
	})

	for i := 0; i < assignContenders; i++ {
		assignWg.Add(1)
		go func() {
			defer assignWg.Done()
			req, _ := http.NewRequest("POST", env.server.URL+"/api/v1/tasks/TGS-0142/assign", bytes.NewReader(payload))
			req.Header.Set("Authorization", "Bearer "+adminTok)
			req.Header.Set("Content-Type", "application/json")
			resp, err := client.Do(req)
			if err != nil {
				errOther.Add(1)
				errMu.Lock()
				if len(errSamples) < 3 {
					errSamples = append(errSamples, err.Error())
				}
				errMu.Unlock()
				return
			}
			b, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			switch resp.StatusCode {
			case http.StatusOK:
				win200.Add(1)
			case http.StatusConflict:
				conflict409.Add(1)
			default:
				errOther.Add(1)
				errMu.Lock()
				if len(errSamples) < 3 {
					errSamples = append(errSamples, resp.Status+" "+string(b))
				}
				errMu.Unlock()
			}
		}()
	}
	assignWg.Wait()

	if win200.Load() != 1 || conflict409.Load() != assignContenders-1 || errOther.Load() != 0 {
		t.Fatalf("contested assign race check failed: win200=%d conflict409=%d other=%d samples=%v", win200.Load(), conflict409.Load(), errOther.Load(), errSamples)
	}
}

func TestCookieSecureAutoProxyHeader(t *testing.T) {
	store, err := sqlstore.OpenSQLite(":memory:")
	if err != nil {
		t.Fatalf("open sqlite memory: %v", err)
	}
	defer func() { _ = store.Close() }()
	if err := store.Migrate(context.Background()); err != nil {
		t.Fatalf("migrate sqlite: %v", err)
	}
	cfg := config.Config{
		AppEnv:             "production",
		CORSAllowedOrigins: []string{"https://pantara.example.com"},
		JWTSecret:          "pantara-unit-test-secret-32-bytes-minimum-key",
		CookieSecureAuto:   true,
		AppBaseURL:         "https://pantara.example.com",
		AIModel:            "gpt-4o-mini",
	}
	c := app.NewContainer(cfg, store, security.RealClock{}, nil)
	if _, err := c.SeedIfEmpty(context.Background(), true); err != nil {
		t.Fatalf("seed arunika: %v", err)
	}

	loginPayload := `{"email":"krisna@pantara.id","password":"` + seeddata.DemoPassword + `"}`

	reqPlain := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", strings.NewReader(loginPayload))
	reqPlain.Header.Set("Content-Type", "application/json")
	recPlain := httptest.NewRecorder()
	c.Handler.ServeHTTP(recPlain, reqPlain)
	if recPlain.Code != http.StatusOK {
		t.Fatalf("expected 200 login on plain http, got %d body=%s", recPlain.Code, recPlain.Body.String())
	}
	for _, ck := range recPlain.Result().Cookies() {
		if ck.Secure {
			t.Fatalf("expected non-secure cookie over plain http, got secure for %s", ck.Name)
		}
	}

	reqHTTPS := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", strings.NewReader(loginPayload))
	reqHTTPS.Header.Set("Content-Type", "application/json")
	reqHTTPS.Header.Set("X-Forwarded-Proto", "https")
	recHTTPS := httptest.NewRecorder()
	c.Handler.ServeHTTP(recHTTPS, reqHTTPS)
	if recHTTPS.Code != http.StatusOK {
		t.Fatalf("expected 200 login on proxied https, got %d body=%s", recHTTPS.Code, recHTTPS.Body.String())
	}
	cookiesHTTPS := recHTTPS.Result().Cookies()
	if len(cookiesHTTPS) < 2 {
		t.Fatalf("expected access + refresh cookies, got %d", len(cookiesHTTPS))
	}
	for _, ck := range cookiesHTTPS {
		if !ck.Secure {
			t.Fatalf("expected secure cookie behind X-Forwarded-Proto: https for %s", ck.Name)
		}
	}
}

type controllableClock struct {
	mu  sync.RWMutex
	now time.Time
}

func (c *controllableClock) Now() time.Time {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.now
}

func (c *controllableClock) Set(t time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = t
}

func TestCorporateFirstAndHRWorkflows(t *testing.T) {
	jakarta := time.FixedZone("WIB", 7*3600)
	clk := &controllableClock{now: time.Date(2026, 9, 29, 10, 0, 0, 0, jakarta)}

	store, err := sqlstore.OpenSQLite(":memory:")
	if err != nil {
		t.Fatalf("open sqlite memory: %v", err)
	}
	if err := store.Migrate(context.Background()); err != nil {
		_ = store.Close()
		t.Fatalf("migrate sqlite: %v", err)
	}
	cfg := config.Config{
		AppEnv:             "test",
		CORSAllowedOrigins: []string{"http://localhost:3000"},
		JWTSecret:          "pantara-unit-test-secret-32-bytes-minimum-key",
		AppBaseURL:         "http://localhost:3000",
		AIModel:            "gpt-4o-mini",
		AITimeout:          5 * time.Second,
	}
	c := app.NewContainer(cfg, store, clk, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if _, err := c.SeedIfEmpty(context.Background(), true); err != nil {
		_ = c.Close()
		t.Fatalf("seed fixed dates: %v", err)
	}
	srv := httptest.NewServer(c.Handler)
	t.Cleanup(func() {
		srv.Close()
		_ = c.Close()
	})
	env := &testEnv{t: t, container: c, server: srv}

	adminTok, _, _, _ := env.login("krisna@pantara.id", seeddata.DemoPassword)
	mgrTok, _, _, _ := env.login("manajer@pantara.id", seeddata.DemoPassword)
	hrTok, _, rHRLogin, bHRLogin := env.login("hr@pantara.id", seeddata.DemoPassword)
	if rHRLogin.StatusCode != http.StatusOK || !strings.Contains(string(bHRLogin), `"home":"/hr"`) {
		t.Fatalf("hr login failed or wrong home: %d %s", rHRLogin.StatusCode, string(bHRLogin))
	}
	bimaTok, _, _, _ := env.login("bima@pantara.id", seeddata.DemoPassword)

	// 1. PUT /saya/availability is blocked (403)
	rSav, _ := env.do("PUT", "/api/v1/saya/availability", bimaTok, nil, map[string]any{"availableHours": 40})
	if rSav.StatusCode != http.StatusForbidden {
		t.Fatalf("PUT /saya/availability expected 403, got %d", rSav.StatusCode)
	}

	// 2. Freelancer vs Employee task rejection + extra time lifecycle
	rInvFl, bInvFl := env.do("POST", "/api/v1/members", hrTok, nil, map[string]any{
		"name":           "Dina Freelance",
		"email":          "dina@pantara.id",
		"role":           "Backend Freelancer",
		"employmentType": "freelancer",
		"division":       "Teknis",
		"team":           "Backend",
	})
	if rInvFl.StatusCode != http.StatusCreated {
		t.Fatalf("hr invite freelancer failed: %d %s", rInvFl.StatusCode, string(bInvFl))
	}
	var flInv struct {
		InviteToken string `json:"inviteToken"`
		Member      struct {
			ID string `json:"id"`
		} `json:"member"`
	}
	_ = json.Unmarshal(bInvFl, &flInv)
	_, _ = env.do("POST", "/api/v1/auth/accept-invite", "", nil, map[string]any{
		"token": flInv.InviteToken, "name": "Dina Freelance", "password": "password1234",
	})
	dinaTok, _, _, _ := env.login("dina@pantara.id", "password1234")
	_, _ = env.do("PUT", "/api/v1/members/"+flInv.Member.ID+"/availability", hrTok, nil, map[string]any{
		"availableHours": 30, "weeklyLimit": 30, "leaveDates": []string{},
	})

	// Create task due 2026-10-01 17:00 WIB, confirm DNA & assign to Bima
	rTC, bTC := env.do("POST", "/api/v1/tasks", mgrTok, nil, map[string]any{
		"projectId":   "klinik",
		"title":       "Implementasi Webhook Pembayaran",
		"description": "Bangun endpoint webhook pembayaran dan validasi signature HMAC.",
		"dueDate":     "2026-10-01",
		"dueTime":     "17:00",
		"priority":    "normal",
	})
	if rTC.StatusCode != http.StatusCreated {
		t.Fatalf("create task failed: %d %s", rTC.StatusCode, string(bTC))
	}
	var tcResp struct {
		Task struct {
			ID string `json:"id"`
		} `json:"task"`
	}
	_ = json.Unmarshal(bTC, &tcResp)
	taskID := tcResp.Task.ID

	rConfB, bConfB := env.do("PUT", "/api/v1/tasks/"+taskID+"/confirm-dna", mgrTok, nil, map[string]any{
		"requirements": []map[string]any{{"competencyId": "backend-api", "level": 2, "p": 1.0, "quote": "webhook backend API"}},
		"complexity":   3, "effortHours": 4, "effortSize": "S", "dependencies": []any{},
	})
	if rConfB.StatusCode != http.StatusOK {
		t.Fatalf("confirm DNA failed: %d %s", rConfB.StatusCode, string(bConfB))
	}
	rAsg, bAsg := env.do("POST", "/api/v1/tasks/"+taskID+"/assign", mgrTok, nil, map[string]any{
		"assignments": []map[string]any{{"memberId": "bima", "hours": 4}},
		"preset":      "seimbang",
		"reasonCode":  "lainnya",
		"note":        "Uji alur penugasan Bima.",
	})
	if rAsg.StatusCode != http.StatusOK {
		t.Fatalf("assign task to bima failed: %d %s", rAsg.StatusCode, string(bAsg))
	}

	// Employee cannot reject assignment (403 reject_not_allowed)
	rRejEmp, bRejEmp := env.do("POST", "/api/v1/saya/tasks/"+taskID+"/respond", bimaTok, nil, map[string]any{
		"accept": false, "reason": "Terlalu banyak beban minggu ini untuk dikerjakan.",
	})
	if rRejEmp.StatusCode != http.StatusForbidden || !strings.Contains(string(bRejEmp), "reject_not_allowed") {
		t.Fatalf("expected 403 reject_not_allowed, got %d %s", rRejEmp.StatusCode, string(bRejEmp))
	}

	// Employee accepts assignment
	rAccEmp, _ := env.do("POST", "/api/v1/saya/tasks/"+taskID+"/respond", bimaTok, nil, map[string]any{"accept": true})
	if rAccEmp.StatusCode != http.StatusOK {
		t.Fatalf("bima accept failed: %d", rAccEmp.StatusCode)
	}

	// Non-assignee gets 403 not_assignee; early request gets 422 too_early
	rNotAsg, bNotAsg := env.do("POST", "/api/v1/saya/tasks/"+taskID+"/extra-time", dinaTok, nil, map[string]any{
		"hours": 2, "reason": "Saya tidak mengerjakan ini tapi coba minta waktu.",
	})
	if rNotAsg.StatusCode != http.StatusForbidden || !strings.Contains(string(bNotAsg), "not_assignee") {
		t.Fatalf("expected 403 not_assignee, got %d %s", rNotAsg.StatusCode, string(bNotAsg))
	}

	rEarly, bEarly := env.do("POST", "/api/v1/saya/tasks/"+taskID+"/extra-time", bimaTok, nil, map[string]any{
		"hours": 2, "reason": "Masih dua hari sebelum deadline tapi minta tambahan.",
	})
	if rEarly.StatusCode != http.StatusUnprocessableEntity || !strings.Contains(string(bEarly), "too_early") {
		t.Fatalf("expected 422 too_early, got %d %s", rEarly.StatusCode, string(bEarly))
	}

	// Move clock to 2026-10-01 15:30 WIB (within 2h of 17:00 deadline) -> 200 OK
	clk.Set(time.Date(2026, 10, 1, 15, 30, 0, 0, jakarta))
	rET, bET := env.do("POST", "/api/v1/saya/tasks/"+taskID+"/extra-time", bimaTok, nil, map[string]any{
		"hours": 2, "reason": "Butuh tambahan waktu untuk pengujian edge case webhook.",
	})
	if rET.StatusCode != http.StatusOK || !strings.Contains(string(bET), `"status":"menunggu"`) {
		t.Fatalf("extra-time request failed: %d %s", rET.StatusCode, string(bET))
	}
	// Duplicate pending request -> 409 extra_time_pending
	rETDup, bETDup := env.do("POST", "/api/v1/saya/tasks/"+taskID+"/extra-time", bimaTok, nil, map[string]any{
		"hours": 1, "reason": "Coba kirim pengajuan tambahan kedua saat masih menunggu.",
	})
	if rETDup.StatusCode != http.StatusConflict || !strings.Contains(string(bETDup), "extra_time_pending") {
		t.Fatalf("expected 409 extra_time_pending, got %d %s", rETDup.StatusCode, string(bETDup))
	}

	// Manager approves extra-time -> remainingHours becomes 6 (4+2), dueDate stays 2026-10-01
	rETDec, bETDec := env.do("POST", "/api/v1/tasks/"+taskID+"/extra-time/decision", mgrTok, nil, map[string]any{"approve": true})
	if rETDec.StatusCode != http.StatusOK || !strings.Contains(string(bETDec), `"remainingHours":6`) {
		t.Fatalf("extra-time decision failed: %d %s", rETDec.StatusCode, string(bETDec))
	}

	// Complete task with qualityScore + result-note
	rDone, bDone := env.do("PATCH", "/api/v1/tasks/"+taskID+"/status", mgrTok, nil, map[string]any{
		"status": "selesai", "actualHours": 5.5, "qualityScore": 92,
	})
	if rDone.StatusCode != http.StatusOK || !strings.Contains(string(bDone), `"completedAt":"2026-10-01"`) || !strings.Contains(string(bDone), `"qualityScore":92`) {
		t.Fatalf("complete with qualityScore failed: %d %s", rDone.StatusCode, string(bDone))
	}
	rNote, bNote := env.do("PATCH", "/api/v1/tasks/"+taskID+"/result-note", mgrTok, nil, map[string]any{"note": "Dokumentasi dan pengujian webhook sangat lengkap."})
	if rNote.StatusCode != http.StatusOK || !strings.Contains(string(bNote), `"Dokumentasi dan pengujian webhook sangat lengkap."`) {
		t.Fatalf("result-note failed: %d %s", rNote.StatusCode, string(bNote))
	}

	// Freelancer reject + change-request workflow
	rTFl, bTFl := env.do("POST", "/api/v1/tasks", mgrTok, nil, map[string]any{
		"projectId":   "klinik",
		"title":       "Optimasi Query Dashboard Klinik",
		"description": "Optimasi indeks PostgreSQL dan query laporan harian klinik.",
		"dueDate":     "2026-10-02",
	})
	var flTask struct {
		Task struct {
			ID string `json:"id"`
		} `json:"task"`
	}
	_ = json.Unmarshal(bTFl, &flTask)
	if rTFl.StatusCode != http.StatusCreated {
		t.Fatalf("create freelancer task failed: %d", rTFl.StatusCode)
	}
	rConfFl, bConfFl := env.do("PUT", "/api/v1/tasks/"+flTask.Task.ID+"/confirm-dna", mgrTok, nil, map[string]any{
		"requirements": []map[string]any{{"competencyId": "sql", "level": 1, "p": 1.0, "quote": "query postgres"}},
		"complexity":   2, "effortHours": 4, "effortSize": "S", "dependencies": []any{},
	})
	if rConfFl.StatusCode != http.StatusOK {
		t.Fatalf("confirm freelancer DNA failed: %d %s", rConfFl.StatusCode, string(bConfFl))
	}
	// Cross-division assignment by Teknis manager is rejected with 403
	if rCrossDiv, _ := env.do("POST", "/api/v1/tasks/"+flTask.Task.ID+"/assign", mgrTok, nil, map[string]any{
		"assignments": []map[string]any{{"memberId": "hana", "hours": 4}},
		"preset":      "seimbang",
	}); rCrossDiv.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 on cross-division member assignment by manager, got %d", rCrossDiv.StatusCode)
	}
	rAsgFl, bAsgFl := env.do("POST", "/api/v1/tasks/"+flTask.Task.ID+"/assign", mgrTok, nil, map[string]any{
		"assignments": []map[string]any{{"memberId": flInv.Member.ID, "hours": 4}},
		"preset":      "seimbang", "reasonCode": "lainnya", "note": "Penugasan langsung ke freelancer SQL.",
	})
	if rAsgFl.StatusCode != http.StatusOK {
		t.Fatalf("assign freelancer task failed: %d %s", rAsgFl.StatusCode, string(bAsgFl))
	}
	// Freelancer change-request creates Task.ChangeRequest & HrRequest, then manager reviews it
	rChg, bChg := env.do("POST", "/api/v1/saya/tasks/"+flTask.Task.ID+"/change-request", dinaTok, nil, map[string]any{
		"reason": "Kontrak minggu ini penuh sehingga butuh penyesuaian tenggat atau bantuan.",
	})
	if rChg.StatusCode != http.StatusOK || !strings.Contains(string(bChg), `"status":"pending"`) {
		t.Fatalf("freelancer change-request failed: %d %s", rChg.StatusCode, string(bChg))
	}
	rChgRev, bChgRev := env.do("POST", "/api/v1/tasks/"+flTask.Task.ID+"/change-request/review", mgrTok, nil, nil)
	if rChgRev.StatusCode != http.StatusOK || !strings.Contains(string(bChgRev), `"status":"reviewed"`) {
		t.Fatalf("review change-request failed: %d %s", rChgRev.StatusCode, string(bChgRev))
	}
	// Freelancer can also reject waiting assignment with reason >= 10 chars
	rFlRej, _ := env.do("POST", "/api/v1/saya/tasks/"+flTask.Task.ID+"/respond", dinaTok, nil, map[string]any{
		"accept": false, "reason": "Bentrok jadwal kontrak dengan klien lain di tanggal yang sama.",
	})
	if rFlRej.StatusCode != http.StatusOK {
		t.Fatalf("freelancer reject expected 200, got %d", rFlRej.StatusCode)
	}

	// 3. CSV Tasks Import (dryRun & commit, incl. external task)
	taskCSV := strings.Join([]string{
		"judul,proyek,tenggat,jam_tenggat,prioritas,dikelola_di,penanggung_jawab,jam,deskripsi",
		"Audit Keamanan Endpoint,klinik,2026-10-02,16:00,tinggi,,,,Lakukan audit OWASP API Top 10 seluruh endpoint klinik sebelum rilis.",
		"Sinkronisasi Board Trello,koperasi,2026-10-02,,normal,Trello Koperasi,bima@pantara.id,3,Koordinasi backlog rilis di Trello",
	}, "\n")
	rDryT, bDryT := env.do("POST", "/api/v1/tasks/import", mgrTok, nil, map[string]any{"csv": taskCSV, "dryRun": true})
	if rDryT.StatusCode != http.StatusOK || strings.Contains(string(bDryT), `"error"`) {
		t.Fatalf("task import dryRun failed: %d %s", rDryT.StatusCode, string(bDryT))
	}
	rImpT, bImpT := env.do("POST", "/api/v1/tasks/import", mgrTok, nil, map[string]any{"csv": taskCSV, "dryRun": false})
	if rImpT.StatusCode != http.StatusOK || !strings.Contains(string(bImpT), `"externalSource":"Trello Koperasi"`) {
		t.Fatalf("task import commit failed: %d %s", rImpT.StatusCode, string(bImpT))
	}

	// 4. Manager reserveRatio update + validation
	rResBad, _ := env.do("PATCH", "/api/v1/workspace/settings", mgrTok, nil, map[string]any{
		"preset": "seimbang", "levelTolerance": 1, "overloadAt": 0.9, "reserveRatio": 0.5,
	})
	if rResBad.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for reserveRatio>0.3, got %d", rResBad.StatusCode)
	}
	rResOK, _ := env.do("PATCH", "/api/v1/workspace/settings", mgrTok, nil, map[string]any{
		"preset": "seimbang", "levelTolerance": 1, "overloadAt": 0.9, "reserveRatio": 0.2,
	})
	if rResOK.StatusCode != http.StatusOK {
		t.Fatalf("reserveRatio 0.2 update failed: %d", rResOK.StatusCode)
	}

	// 5. Parallel Leave Request (Employee submits -> Manager approves -> HR approves -> leaveDates updated)
	rLeaveSub, bLeaveSub := env.do("POST", "/api/v1/saya/leave-requests", bimaTok, nil, map[string]any{
		"start": "2026-10-05", "end": "2026-10-06", "type": "tahunan", "reason": "Menghadiri acara wisuda keluarga di Bandung.",
	})
	if rLeaveSub.StatusCode != http.StatusCreated {
		t.Fatalf("create leave request failed: %d %s", rLeaveSub.StatusCode, string(bLeaveSub))
	}
	var leaveMem struct {
		Member struct {
			LeaveRequests []struct {
				ID string `json:"id"`
			} `json:"leaveRequests"`
		} `json:"member"`
	}
	_ = json.Unmarshal(bLeaveSub, &leaveMem)
	reqID := leaveMem.Member.LeaveRequests[0].ID

	rMgrLeave, bMgrLeave := env.do("POST", "/api/v1/members/bima/leave-requests/"+reqID+"/decision", mgrTok, nil, map[string]any{"approve": true})
	var mgrLeaveRes struct {
		Member struct {
			LeaveDates []string `json:"leaveDates"`
		} `json:"member"`
	}
	_ = json.Unmarshal(bMgrLeave, &mgrLeaveRes)
	if rMgrLeave.StatusCode != http.StatusOK || len(mgrLeaveRes.Member.LeaveDates) != 0 {
		t.Fatalf("manager leave approve should wait for HR before updating leaveDates: %d %s", rMgrLeave.StatusCode, string(bMgrLeave))
	}
	rMgrLeaveDup, _ := env.do("POST", "/api/v1/members/bima/leave-requests/"+reqID+"/decision", mgrTok, nil, map[string]any{"approve": true})
	if rMgrLeaveDup.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409 on duplicate manager leave decision, got %d", rMgrLeaveDup.StatusCode)
	}
	rHRLeave, bHRLeave := env.do("POST", "/api/v1/hr/leave-requests/"+reqID+"/decision", hrTok, nil, map[string]any{"approve": true})
	var hrLeaveRes struct {
		Member struct {
			LeaveDates []string `json:"leaveDates"`
		} `json:"member"`
	}
	_ = json.Unmarshal(bHRLeave, &hrLeaveRes)
	if rHRLeave.StatusCode != http.StatusOK || len(hrLeaveRes.Member.LeaveDates) != 2 {
		t.Fatalf("HR second approval should populate 2 workdays into leaveDates: %d %s", rHRLeave.StatusCode, string(bHRLeave))
	}

	// 6. HR Console: divisions, placement, member import, HR overrides + manager ignores weeklyLimit, HR settings, inbox requests
	rDivC, _ := env.do("POST", "/api/v1/hr/divisions", hrTok, nil, map[string]any{"name": "Produk"})
	if rDivC.StatusCode != http.StatusCreated {
		t.Fatalf("create division failed: %d", rDivC.StatusCode)
	}
	rPlace, bPlace := env.do("POST", "/api/v1/hr/members/place", hrTok, nil, map[string]any{
		"ids": []string{"bima"}, "division": "Produk", "team": "Core API",
	})
	if rPlace.StatusCode != http.StatusOK || !strings.Contains(string(bPlace), `"division":"Produk"`) {
		t.Fatalf("place members failed: %d %s", rPlace.StatusCode, string(bPlace))
	}
	rDivRen, bDivRen := env.do("PATCH", "/api/v1/hr/divisions/Produk", hrTok, nil, map[string]any{"name": "Product & Tech"})
	var divRenRes struct {
		Division string `json:"division"`
	}
	_ = json.Unmarshal(bDivRen, &divRenRes)
	if rDivRen.StatusCode != http.StatusOK || divRenRes.Division != "Product & Tech" {
		t.Fatalf("rename division failed: %d %s", rDivRen.StatusCode, string(bDivRen))
	}

	memCSV := "nama,email,jabatan,jenis,tim,divisi,jam\nSari Wulandari,sari@pantara.id,UI Designer,freelancer,Design System,Product & Tech,25\n"
	rImpM, bImpM := env.do("POST", "/api/v1/members/import", hrTok, nil, map[string]any{"csv": memCSV, "dryRun": false})
	if rImpM.StatusCode != http.StatusOK || !strings.Contains(string(bImpM), `"employmentType":"freelancer"`) {
		t.Fatalf("member import failed: %d %s", rImpM.StatusCode, string(bImpM))
	}

	// Manager cannot change weeklyLimit via PATCH /members/:id; HR sets and clears override cleanly
	_, _ = env.do("PATCH", "/api/v1/members/bima", mgrTok, nil, map[string]any{"name": "Bima Pradana", "weeklyLimit": 12})
	rHROv, bHROv := env.do("PATCH", "/api/v1/members/bima", hrTok, nil, map[string]any{
		"workHoursOverride": 32, "reserveHoursOverride": 4,
	})
	if rHROv.StatusCode != http.StatusOK || !strings.Contains(string(bHROv), `"weeklyLimit":36`) || !strings.Contains(string(bHROv), `"workHoursOverride":32`) {
		t.Fatalf("HR override or manager weeklyLimit-ignore check failed: %d %s", rHROv.StatusCode, string(bHROv))
	}
	rHRClear, bHRClear := env.do("PATCH", "/api/v1/members/bima", hrTok, nil, map[string]any{"workHoursOverride": nil})
	if rHRClear.StatusCode != http.StatusOK || strings.Contains(string(bHRClear), `"workHoursOverride"`) {
		t.Fatalf("expected workHoursOverride null to clear field: %d %s", rHRClear.StatusCode, string(bHRClear))
	}

	rHRS, _ := env.do("PUT", "/api/v1/hr/settings", hrTok, nil, map[string]any{"weeklyHours": 40, "reserveHours": 4})
	if rHRS.StatusCode != http.StatusOK {
		t.Fatalf("PUT /hr/settings failed: %d", rHRS.StatusCode)
	}
	rHRReqC, bHRReqC := env.do("POST", "/api/v1/hr/requests", bimaTok, nil, map[string]any{
		"title": "Butuh monitor tambahan", "description": "Layar tambahan untuk pengerjaan modul dashboard.",
	})
	if rHRReqC.StatusCode != http.StatusCreated {
		t.Fatalf("create HR request failed: %d %s", rHRReqC.StatusCode, string(bHRReqC))
	}
	var hrReqResp struct {
		Request struct {
			ID string `json:"id"`
		} `json:"request"`
	}
	_ = json.Unmarshal(bHRReqC, &hrReqResp)
	_, _ = env.do("POST", "/api/v1/hr/requests/"+hrReqResp.Request.ID+"/read", hrTok, nil, nil)
	rHRHnd, bHRHnd := env.do("POST", "/api/v1/hr/requests/"+hrReqResp.Request.ID+"/handle", hrTok, nil, nil)
	if rHRHnd.StatusCode != http.StatusOK || !strings.Contains(string(bHRHnd), `"handled":true`) {
		t.Fatalf("handle HR request failed: %d %s", rHRHnd.StatusCode, string(bHRHnd))
	}

	// 7. Performance Config (HR) & Monthly Performance Review (Manager) + 409 Duplicate Check
	rPC, _ := env.do("PUT", "/api/v1/hr/performance-config", hrTok, nil, map[string]any{
		"automaticWeight": 40,
		"criteria": []map[string]any{
			{"id": "collaboration", "name": "Kolaborasi", "weight": 60, "active": true},
			{"id": "responsibility", "name": "Tanggung jawab", "weight": 40, "active": true},
		},
	})
	if rPC.StatusCode != http.StatusOK {
		t.Fatalf("PUT /hr/performance-config failed: %d", rPC.StatusCode)
	}
	rRev, bRev := env.do("POST", "/api/v1/manager/performance-reviews", mgrTok, nil, map[string]any{
		"memberId": "bima",
		"period":   "2026-10",
		"note":     "Eksekusi webhook tepat waktu dan kualitas solid.",
		"criteria": []map[string]any{
			{"id": "collaboration", "score": 88},
			{"id": "responsibility", "score": 92},
		},
	})
	if rRev.StatusCode != http.StatusCreated || !strings.Contains(string(bRev), `"onTimeScore":100`) || !strings.Contains(string(bRev), `"qualityScore":92`) {
		t.Fatalf("create performance review failed: %d %s", rRev.StatusCode, string(bRev))
	}
	rRevDup, _ := env.do("POST", "/api/v1/manager/performance-reviews", mgrTok, nil, map[string]any{
		"memberId": "bima",
		"period":   "2026-10",
		"note":     "Duplikat periode yang sama.",
		"criteria": []map[string]any{
			{"id": "collaboration", "score": 80},
			{"id": "responsibility", "score": 80},
		},
	})
	if rRevDup.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409 on duplicate monthly performance review, got %d", rRevDup.StatusCode)
	}
	rRevList, bRevList := env.do("GET", "/api/v1/hr/performance-reviews?period=2026-10&memberId=bima", hrTok, nil, nil)
	if rRevList.StatusCode != http.StatusOK || !strings.Contains(string(bRevList), `"memberId":"bima"`) {
		t.Fatalf("GET /hr/performance-reviews failed: %d %s", rRevList.StatusCode, string(bRevList))
	}

	// Admin check remains reachable
	rAdmBoot, _ := env.do("GET", "/api/v1/workspace/bootstrap", adminTok, nil, nil)
	if rAdmBoot.StatusCode != http.StatusOK {
		t.Fatalf("admin bootstrap failed: %d", rAdmBoot.StatusCode)
	}
}

func TestHubWorkflowFollowUpsAndNotifications(t *testing.T) {
	env := newTestEnv(t, true)
	adminTok, _, _, _ := env.login("krisna@pantara.id", seeddata.DemoPassword)
	mgrTok, _, _, _ := env.login("manajer@pantara.id", seeddata.DemoPassword)
	hrTok, _, _, _ := env.login("hr@pantara.id", seeddata.DemoPassword)
	bimaTok, _, _, _ := env.login("bima@pantara.id", seeddata.DemoPassword)
	hanaTok, _, _, _ := env.login("hana@pantara.id", seeddata.DemoPassword)

	// 1. Live SSE pub/sub stream receives notification events promptly on mutation
	sseReq, _ := http.NewRequest("GET", env.server.URL+"/api/v1/notifications/stream", nil)
	sseReq.Header.Set("Authorization", "Bearer "+bimaTok)
	sseResp, sseErr := http.DefaultClient.Do(sseReq)
	if sseErr != nil {
		t.Fatalf("open sse stream: %v", sseErr)
	}
	defer sseResp.Body.Close()

	// 2. Freelancer proposal semantics + Manager division isolation + Bootstrap RBAC isolation
	if rCrossCreate, _ := env.do("POST", "/api/v1/tasks", mgrTok, nil, map[string]any{
		"projectId":    "klinik",
		"departmentId": "div-Operasional",
		"title":        "Tawaran Modul Lintas Divisi",
		"description":  "Manager Teknis tidak boleh membuat tugas di divisi lain.",
		"dueDate":      time.Now().AddDate(0, 0, 5).Format("2006-01-02"),
		"priority":     "normal",
		"draft":        false,
	}); rCrossCreate.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 when Teknis manager creates div-Operasional task, got %d", rCrossCreate.StatusCode)
	}
	rTProp, bTProp := env.do("POST", "/api/v1/tasks", adminTok, nil, map[string]any{
		"projectId":    "klinik",
		"departmentId": "div-Operasional",
		"title":        "Tawaran Modul Freelancer Hub",
		"description":  "Implementasi tampilan papan kerja dan integrasi notifikasi tugas freelancer.",
		"dueDate":      time.Now().AddDate(0, 0, 5).Format("2006-01-02"),
		"priority":     "normal",
		"draft":        false,
	})
	if rTProp.StatusCode != http.StatusCreated {
		t.Fatalf("create task with departmentId failed: %d %s", rTProp.StatusCode, string(bTProp))
	}
	var tPropResp struct {
		Task struct {
			ID string `json:"id"`
		} `json:"task"`
	}
	_ = json.Unmarshal(bTProp, &tPropResp)
	propTaskID := tPropResp.Task.ID

	_, _ = env.do("PUT", "/api/v1/tasks/"+propTaskID+"/confirm-dna", adminTok, nil, map[string]any{
		"requirements": []map[string]any{{"competencyId": "react", "level": 1, "p": 1.0, "quote": "tampilan papan kerja"}},
		"complexity":   2, "effortHours": 4, "effortSize": "S", "dependencies": []any{},
	})
	rCand, bCand := env.do("GET", "/api/v1/tasks/"+propTaskID+"/candidates?preset=seimbang", adminTok, nil, nil)
	if rCand.StatusCode != http.StatusOK {
		t.Fatalf("candidates lookup failed: %d %s", rCand.StatusCode, string(bCand))
	}
	readHanaBefore := func() float64 {
		rSim, bSim := env.do("POST", "/api/v1/tasks/TGS-0142/simulate", adminTok, nil, map[string]any{
			"assignments": []map[string]any{{"memberId": "hana", "hours": 4}},
		})
		if rSim.StatusCode != http.StatusOK {
			t.Fatalf("simulate failed: %d %s", rSim.StatusCode, string(bSim))
		}
		var simParsed struct {
			Simulation struct {
				Rows []struct {
					Member struct {
						ID string `json:"id"`
					} `json:"member"`
					Before float64 `json:"before"`
				} `json:"rows"`
			} `json:"simulation"`
		}
		_ = json.Unmarshal(bSim, &simParsed)
		for _, r := range simParsed.Simulation.Rows {
			if r.Member.ID == "hana" {
				return r.Before
			}
		}
		t.Fatalf("hana missing from simulate rows")
		return 0
	}
	hanaBeforeAssign := readHanaBefore()

	rAsgHana, bAsgHana := env.do("POST", "/api/v1/tasks/"+propTaskID+"/assign", adminTok, nil, map[string]any{
		"assignments": []map[string]any{{"memberId": "hana", "hours": 4}},
		"preset":      "seimbang",
		"reasonCode":  "lainnya",
		"note":        "Uji tawaran freelancer proposal.",
	})
	if rAsgHana.StatusCode != http.StatusOK || !strings.Contains(string(bAsgHana), `"proposal":true`) || !strings.Contains(string(bAsgHana), `"offer":true`) {
		t.Fatalf("expected freelancer proposal=true & offer=true: %d %s", rAsgHana.StatusCode, string(bAsgHana))
	}
	// Simulate another open task: Hana's 'before' allocated hours must not increase while propTaskID is still a proposal
	if hanaDuringProposal := readHanaBefore(); hanaDuringProposal != hanaBeforeAssign {
		t.Fatalf("expected Hana allocated unchanged while proposal pending (before=%.2f during=%.2f)", hanaBeforeAssign, hanaDuringProposal)
	}

	// Hana bootstrap must NOT expose unassigned tasks or HR follow-ups/requests
	rHanaBoot, bHanaBoot := env.do("GET", "/api/v1/workspace/bootstrap", hanaTok, nil, nil)
	if rHanaBoot.StatusCode != http.StatusOK {
		t.Fatalf("hana bootstrap failed: %d %s", rHanaBoot.StatusCode, string(bHanaBoot))
	}
	if strings.Contains(string(bHanaBoot), `"TGS-0142"`) || strings.Contains(string(bHanaBoot), `"hrRequests"`) || strings.Contains(string(bHanaBoot), `"CUTI-fikri-1"`) {
		t.Fatalf("RBAC leak in member bootstrap: %s", string(bHanaBoot))
	}

	// Hana cannot move Kanban workflow before accepting proposal
	rPreWf, _ := env.do("PATCH", "/api/v1/tasks/"+propTaskID+"/workflow", hanaTok, nil, map[string]any{"stage": "doing"})
	if rPreWf.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409 moving unaccepted proposal workflow, got %d", rPreWf.StatusCode)
	}

	// Hana accepts -> proposal becomes false, workflow moves doing -> blocked -> done
	rAccHana, bAccHana := env.do("POST", "/api/v1/saya/tasks/"+propTaskID+"/respond", hanaTok, nil, map[string]any{"accept": true})
	if rAccHana.StatusCode != http.StatusOK || strings.Contains(string(bAccHana), `"proposal":true`) {
		t.Fatalf("expected proposal cleared on accept: %d %s", rAccHana.StatusCode, string(bAccHana))
	}
	if rBlkShort, _ := env.do("PATCH", "/api/v1/tasks/"+propTaskID+"/workflow", hanaTok, nil, map[string]any{"stage": "blocked", "reason": "kurang"}); rBlkShort.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 on short blocked reason, got %d", rBlkShort.StatusCode)
	}
	rBlk, bBlk := env.do("PATCH", "/api/v1/tasks/"+propTaskID+"/workflow", hanaTok, nil, map[string]any{
		"stage": "blocked", "reason": "Menunggu kredensial staging dari tim infra.",
	})
	if rBlk.StatusCode != http.StatusOK || !strings.Contains(string(bBlk), `"workStage":"blocked"`) {
		t.Fatalf("expected blocked stage update: %d %s", rBlk.StatusCode, string(bBlk))
	}
	if _, bAdmNotifs := env.do("GET", "/api/v1/notifications", adminTok, nil, nil); !strings.Contains(string(bAdmNotifs), "blocked-"+propTaskID) {
		t.Fatalf("expected blocked-%s notification for manager/admin, got %s", propTaskID, string(bAdmNotifs))
	}
	// Non-assignee Bima cannot mutate Hana's workflow; cross-division Teknis manager cannot comment on Operasional/Desain task
	if rBimaForb, _ := env.do("PATCH", "/api/v1/tasks/"+propTaskID+"/workflow", bimaTok, nil, map[string]any{"stage": "doing"}); rBimaForb.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 on non-assignee workflow move, got %d", rBimaForb.StatusCode)
	}
	if rMgrCrossCmt, _ := env.do("POST", "/api/v1/tasks/"+propTaskID+"/comments", mgrTok, nil, map[string]any{
		"text": "Cross div check", "mentions": []string{},
	}); rMgrCrossCmt.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 on cross-division manager comment, got %d", rMgrCrossCmt.StatusCode)
	}

	// 3. Task Comments & @mention read access + Notification
	rCmt, bCmt := env.do("POST", "/api/v1/tasks/"+propTaskID+"/comments", adminTok, nil, map[string]any{
		"text":     "Tolong cek endpoint webhook @Bima Pradana",
		"mentions": []string{"bima"},
	})
	if rCmt.StatusCode != http.StatusCreated || !strings.Contains(string(bCmt), `"bima"`) {
		t.Fatalf("add comment failed: %d %s", rCmt.StatusCode, string(bCmt))
	}
	if rBimaRead, _ := env.do("GET", "/api/v1/tasks/"+propTaskID, bimaTok, nil, nil); rBimaRead.StatusCode != http.StatusOK {
		t.Fatalf("expected mentioned member Bima to read task, got %d", rBimaRead.StatusCode)
	}

	// Complete workflow -> blocked notification auto-clears
	rDoneWf, bDoneWf := env.do("PATCH", "/api/v1/tasks/"+propTaskID+"/workflow", hanaTok, nil, map[string]any{"stage": "done", "actualHours": 3.5})
	if rDoneWf.StatusCode != http.StatusOK || !strings.Contains(string(bDoneWf), `"status":"selesai"`) {
		t.Fatalf("complete via workflow failed: %d %s", rDoneWf.StatusCode, string(bDoneWf))
	}
	if _, bAdmAfterDone := env.do("GET", "/api/v1/notifications", adminTok, nil, nil); strings.Contains(string(bAdmAfterDone), "blocked-"+propTaskID) {
		t.Fatalf("expected blocked-%s cleared after done", propTaskID)
	}

	// 4. Collaboration Hub: Divisions sync to Departments + Announcements + Guests
	if rDiv, _ := env.do("POST", "/api/v1/hr/divisions", hrTok, nil, map[string]any{"name": "Operasional"}); rDiv.StatusCode != http.StatusCreated {
		t.Fatalf("create division failed: %d", rDiv.StatusCode)
	}
	rHub, bHub := env.do("GET", "/api/v1/hub", mgrTok, nil, nil)
	if rHub.StatusCode != http.StatusOK || !strings.Contains(string(bHub), `"departments"`) {
		t.Fatalf("GET /hub failed: %d %s", rHub.StatusCode, string(bHub))
	}
	rAnn, bAnn := env.do("POST", "/api/v1/hub/announcements", hrTok, nil, map[string]any{
		"title": "Jadwal Libur Nasional",
		"body":  "Kantor libur hari Jumat; freelancer silakan atur jadwal serah terima.",
	})
	if rAnn.StatusCode != http.StatusCreated {
		t.Fatalf("create announcement failed: %d %s", rAnn.StatusCode, string(bAnn))
	}
	var annResp struct {
		Announcement struct {
			ID string `json:"id"`
		} `json:"announcement"`
	}
	_ = json.Unmarshal(bAnn, &annResp)
	// Non-author Bima cannot delete; Manager can withdraw HR announcement
	if rDelBima, _ := env.do("DELETE", "/api/v1/hub/announcements/"+annResp.Announcement.ID, bimaTok, nil, nil); rDelBima.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for member deleting announcement, got %d", rDelBima.StatusCode)
	}
	if rDelMgr, _ := env.do("DELETE", "/api/v1/hub/announcements/"+annResp.Announcement.ID, mgrTok, nil, nil); rDelMgr.StatusCode != http.StatusOK {
		t.Fatalf("expected manager delete announcement 200, got %d", rDelMgr.StatusCode)
	}

	// Add Hub guest on seeded division hub
	var hubParsed struct {
		Departments []struct {
			ID string `json:"id"`
		} `json:"departments"`
	}
	_ = json.Unmarshal(bHub, &hubParsed)
	if len(hubParsed.Departments) == 0 {
		t.Fatalf("expected seeded departments in hub")
	}
	rGuest, bGuest := env.do("PUT", "/api/v1/hub/departments/"+hubParsed.Departments[0].ID+"/guests", hrTok, nil, map[string]any{
		"email": "bima@pantara.id", "add": true,
	})
	if rGuest.StatusCode != http.StatusOK || !strings.Contains(string(bGuest), "bima@pantara.id") {
		t.Fatalf("set hub guest failed: %d %s", rGuest.StatusCode, string(bGuest))
	}

	// 5. HR Follow-Ups persistence & RBAC
	if rForbFU, _ := env.do("GET", "/api/v1/hr/follow-ups", mgrTok, nil, nil); rForbFU.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for non-HR GET /hr/follow-ups, got %d", rForbFU.StatusCode)
	}
	rCon, bCon := env.do("PUT", "/api/v1/hr/follow-ups/contracts/hana", hrTok, nil, map[string]any{
		"fixedTerm": true, "endDate": "2026-12-31",
	})
	if rCon.StatusCode != http.StatusOK || !strings.Contains(string(bCon), `"2026-12-31"`) {
		t.Fatalf("save contract follow-up failed: %d %s", rCon.StatusCode, string(bCon))
	}
	rRen, bRen := env.do("PUT", "/api/v1/hr/follow-ups/renewals", hrTok, nil, map[string]any{
		"key": `["hana","2026-10"]`, "outcome": "renew", "reason": "Kualitas UI sangat konsisten.", "evidence": propTaskID,
	})
	if rRen.StatusCode != http.StatusOK || !strings.Contains(string(bRen), `"renew"`) {
		t.Fatalf("save renewal follow-up failed: %d %s", rRen.StatusCode, string(bRen))
	}
	rDev, bDev := env.do("PUT", "/api/v1/hr/follow-ups/development", hrTok, nil, map[string]any{
		"key": `["individual","bima","2026-10"]`, "goal": "Arsitektur event-driven", "action": "Pairing Go SSE broker", "reviewDate": "2026-11-15",
	})
	if rDev.StatusCode != http.StatusOK || !strings.Contains(string(bDev), `"Arsitektur event-driven"`) {
		t.Fatalf("save development follow-up failed: %d %s", rDev.StatusCode, string(bDev))
	}

	// 6. Bugfixes: weeklyLimit persistence without availableHours & user deactivation session revocation
	rWLim, bWLim := env.do("PATCH", "/api/v1/members/bima", hrTok, nil, map[string]any{"weeklyLimit": 32})
	if rWLim.StatusCode != http.StatusOK || !strings.Contains(string(bWLim), `"weeklyLimit":32`) {
		t.Fatalf("expected weeklyLimit=32 persisted without availableHours: %d %s", rWLim.StatusCode, string(bWLim))
	}

	rInvNew, bInvNew := env.do("POST", "/api/v1/members", adminTok, nil, map[string]any{
		"name": "Novi Test", "email": "novi@pantara.id", "role": "QA", "access": "anggota",
	})
	var invNew struct {
		Member struct {
			ID string `json:"id"`
		} `json:"member"`
		InviteToken string `json:"inviteToken"`
	}
	_ = json.Unmarshal(bInvNew, &invNew)
	if rInvNew.StatusCode != http.StatusCreated {
		t.Fatalf("create member novi failed: %d", rInvNew.StatusCode)
	}
	rAccNovi, bAccNovi := env.do("POST", "/api/v1/auth/accept-invite", "", nil, map[string]any{
		"token": invNew.InviteToken, "name": "Novi Putri", "password": "PasswordKuat123!",
	})
	if rAccNovi.StatusCode != http.StatusOK {
		t.Fatalf("accept invite novi failed: %d %s", rAccNovi.StatusCode, string(bAccNovi))
	}
	var accNovi struct {
		AccessToken string `json:"accessToken"`
	}
	_ = json.Unmarshal(bAccNovi, &accNovi)
	_, _ = env.do("PATCH", "/api/v1/members/"+invNew.Member.ID, hrTok, nil, map[string]any{"isActive": false})
	if rMeAfterDeact, _ := env.do("GET", "/api/v1/auth/me", accNovi.AccessToken, nil, nil); rMeAfterDeact.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 after HR deactivated member via PATCH /members/:id, got %d", rMeAfterDeact.StatusCode)
	}

	// 7. NotifyPrefs suppresses reminder alerts & SSE stream received events
	_, _ = env.do("PATCH", "/api/v1/account/notifications", mgrTok, nil, map[string]any{
		"assigned": true, "rejected": true, "reminder": false,
	})
	_, bPrefNotifs := env.do("GET", "/api/v1/notifications", mgrTok, nil, nil)
	if strings.Contains(string(bPrefNotifs), `"avail-`) {
		t.Fatalf("expected reminder=false to suppress avail-* reminder alerts: %s", string(bPrefNotifs))
	}

	// Verify live SSE stream received initial snapshot and pushed mutation events
	sseDone := make(chan string, 1)
	go func() {
		buf := make([]byte, 4096)
		var sb strings.Builder
		for {
			n, err := sseResp.Body.Read(buf)
			if n > 0 {
				sb.Write(buf[:n])
				if strings.Contains(sb.String(), "event: notification") || strings.Contains(sb.String(), "event: task_updated") {
					sseDone <- sb.String()
					return
				}
			}
			if err != nil {
				sseDone <- sb.String()
				return
			}
		}
	}()
	select {
	case out := <-sseDone:
		if !strings.Contains(out, "event: ready") || (!strings.Contains(out, "event: notification") && !strings.Contains(out, "event: task_updated")) {
			t.Fatalf("expected SSE ready and live event push, got: %s", out)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for live SSE event push")
	}
}
