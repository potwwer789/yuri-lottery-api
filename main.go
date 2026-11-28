package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math/big"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/cors"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type Server struct {
	db *pgxpool.Pool
}

type badReq struct{ msg string }

func (e badReq) Error() string { return e.msg }

func main() {
	ctx := context.Background()
	dbURL := strings.TrimSpace(os.Getenv("DATABASE_URL"))
	if dbURL == "" {
		log.Fatal("缺少環境變數 DATABASE_URL")
	}
	db, err := pgxpool.New(ctx, dbURL)
	if err != nil {
		log.Fatalf("連線 Neon 失敗: %v", err)
	}
	defer db.Close()

	s := &Server{db: db}
	r := chi.NewRouter()
	r.Use(cors.Handler(cors.Options{
		AllowedOrigins: []string{"*"},
		AllowedMethods: []string{"GET", "POST", "OPTIONS"},
		AllowedHeaders: []string{"Content-Type", "X-Password"},
	}))

	r.Get("/api/state", s.handleGetState)
	r.Post("/api/auth", s.handleAuth)
	r.Post("/api/draw", s.handleDraw)
	r.Post("/api/screen", s.handleScreen)
	r.Post("/api/settings", s.handleSettings)
	r.Post("/api/password", s.handlePassword)
	r.Post("/api/import", s.handleImport)
	r.Post("/api/forfeit", s.handleForfeit)
	r.Post("/api/editwinner", s.handleEditWinner)
	r.Post("/api/deletewinner", s.handleDeleteWinner)
	r.Post("/api/cleartest", s.handleClearTest)
	r.Post("/api/reset", s.handleReset)

	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}
	log.Printf("Go 後端啟動於 :%s", port)
	if err := http.ListenAndServe(":"+port, r); err != nil {
		log.Fatal(err)
	}
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, err error) {
	var b badReq
	if errors.As(err, &b) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": b.msg})
		return
	}
	writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
}

func (s *Server) getRole(ctx context.Context, pw string) string {
	pw = strings.TrimSpace(pw)
	if pw == "" {
		return ""
	}
	var adminPW, hostPW string
	err := s.db.QueryRow(ctx, `SELECT admin_password, host_password FROM app_settings WHERE id = 1`).Scan(&adminPW, &hostPW)
	if err != nil {
		return ""
	}
	if pw == adminPW {
		return "admin"
	}
	if pw == hostPW {
		return "host"
	}
	return ""
}

func (s *Server) handleAuth(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Role string `json:"role"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	got := s.getRole(r.Context(), r.Header.Get("X-Password"))
	if body.Role == "admin" {
		if got == "admin" {
			writeJSON(w, 200, map[string]any{"ok": true})
			return
		}
		writeJSON(w, 401, map[string]any{"error": "管理員密碼錯誤"})
		return
	}
	if got != "" {
		writeJSON(w, 200, map[string]any{"ok": true})
		return
	}
	writeJSON(w, 401, map[string]any{"error": "主持人密碼錯誤"})
}

func (s *Server) handleGetState(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	var (
		openingURL, closingURL, screenMode string
		testMode                           bool
		titlesRaw                          []byte
	)
	err := s.db.QueryRow(ctx, `
		SELECT opening_url, closing_url, screen_mode, test_mode, titles
		FROM app_settings WHERE id = 1
	`).Scan(&openingURL, &closingURL, &screenMode, &testMode, &titlesRaw)
	if err != nil {
		writeErr(w, err)
		return
	}
	titles := map[string]string{}
	_ = json.Unmarshal(titlesRaw, &titles)

	type partDTO struct {
		ID      string `json:"id"`
		Company string `json:"company"`
		Dept    string `json:"dept"`
		Name    string `json:"name"`
		English string `json:"english"`
	}
	parts := []partDTO{}
	pRows, err := s.db.Query(ctx, `SELECT emp_id, company, dept, name, english FROM participants WHERE is_test = $1 ORDER BY id ASC`, testMode)
	if err != nil {
		writeErr(w, err)
		return
	}
	defer pRows.Close()
	for pRows.Next() {
		var p partDTO
		if err := pRows.Scan(&p.ID, &p.Company, &p.Dept, &p.Name, &p.English); err == nil {
			parts = append(parts, p)
		}
	}

	type prizeDTO struct {
		ID        string `json:"id"`
		PrizeName string `json:"prizeName"`
		Count     int    `json:"count"`
	}
	prizes := []prizeDTO{}
	prRows, err := s.db.Query(ctx, `SELECT prize_id, prize_name, quota FROM prizes WHERE is_test = $1 ORDER BY id ASC`, testMode)
	if err != nil {
		writeErr(w, err)
		return
	}
	defer prRows.Close()
	for prRows.Next() {
		var pr prizeDTO
		if err := prRows.Scan(&pr.ID, &pr.PrizeName, &pr.Count); err == nil {
			prizes = append(prizes, pr)
		}
	}

	type winDTO struct {
		RowID         int64  `json:"rowId"`
		ParticipantID string `json:"participantId"`
		PrizeID       string `json:"prizeId"`
		PrizeName     string `json:"prizeName"`
		Type          string `json:"type"`
		Company       string `json:"company"`
		Dept          string `json:"dept"`
		Name          string `json:"name"`
		English       string `json:"english"`
		Time          string `json:"time"`
		Status        string `json:"status"`
	}
	winners := []winDTO{}
	wRows, err := s.db.Query(ctx, `
		SELECT id, participant_emp_id, prize_id, prize_name, draw_type, company, dept, name, english, won_time, status
		FROM winners WHERE is_test = $1 ORDER BY id DESC
	`, testMode)
	if err != nil {
		writeErr(w, err)
		return
	}
	defer wRows.Close()
	for wRows.Next() {
		var w winDTO
		if err := wRows.Scan(&w.RowID, &w.ParticipantID, &w.PrizeID, &w.PrizeName, &w.Type, &w.Company, &w.Dept, &w.Name, &w.English, &w.Time, &w.Status); err == nil {
			winners = append(winners, w)
		}
	}

	var evID, evTitle string
	var evPayload []byte
	var latestEvent any
	err = s.db.QueryRow(ctx, `
		SELECT event_id, title, payload FROM draw_events WHERE is_test = $1 ORDER BY id DESC LIMIT 1
	`, testMode).Scan(&evID, &evTitle, &evPayload)
	if err == nil {
		var list []map[string]string
		_ = json.Unmarshal(evPayload, &list)
		latestEvent = map[string]any{
			"id":      evID,
			"title":   evTitle,
			"winners": list,
			"test":    testMode,
		}
	}

	writeJSON(w, 200, map[string]any{
		"participants": parts,
		"prizes":       prizes,
		"winners":      winners,
		"event":        latestEvent,
		"settings": map[string]any{
			"openingUrl": openingURL,
			"closingUrl": closingURL,
			"screenMode": screenMode,
			"testMode":   testMode,
			"titles":     titles,
		},
	})
}

type drawInput struct {
	Type    string `json:"type"`
	PrizeID string `json:"prizeId"`
	Title   string `json:"title"`
	Count   int    `json:"count"`
}

func execDrawTx(ctx context.Context, tx pgx.Tx, testMode bool, screenMode string, in drawInput) (int, error) {
	cat := "一般獎"
	if in.Type == "EXTRA" {
		cat = "加碼獎"
	}

	rows, err := tx.Query(ctx, `
		SELECT p.emp_id, p.company, p.dept, p.name, p.english
		FROM participants p
		WHERE p.is_test = $1
		  AND NOT EXISTS (
			SELECT 1 FROM winners w
			WHERE w.is_test = $1
			  AND w.participant_emp_id = p.emp_id
			  AND w.draw_type = $2
		  )
	`, testMode, cat)
	if err != nil {
		return 0, err
	}
	defer rows.Close()

	type cand struct{ empID, company, dept, name, english string }
	var pool []cand
	for rows.Next() {
		var c cand
		if err := rows.Scan(&c.empID, &c.company, &c.dept, &c.name, &c.english); err != nil {
			return 0, err
		}
		pool = append(pool, c)
	}
	if len(pool) == 0 {
		return 0, badReq{fmt.Sprintf("所有人均已中過%s，沒有剩餘可抽的同仁！", cat)}
	}

	n := in.Count
	if n < 1 {
		n = 1
	}
	prizeName := strings.TrimSpace(in.Title)
	prizeID := "EXTRA"

	if in.Type != "EXTRA" {
		var quota, used int
		if err := tx.QueryRow(ctx, `SELECT prize_name, quota FROM prizes WHERE is_test = $1 AND prize_id = $2`, testMode, in.PrizeID).Scan(&prizeName, &quota); err != nil {
			return 0, badReq{"找不到該獎項"}
		}
		_ = tx.QueryRow(ctx, `SELECT COUNT(*) FROM winners WHERE is_test = $1 AND prize_id = $2 AND status <> '棄權'`, testMode, in.PrizeID).Scan(&used)
		rem := quota - used
		if rem <= 0 {
			return 0, badReq{"該獎項數量已被全數抽完！"}
		}
		if n > rem {
			n = rem
		}
		prizeID = in.PrizeID
	} else if prizeName == "" {
		prizeName = "現場加碼特別獎"
	}

	if n > len(pool) {
		n = len(pool)
	}

	for i := len(pool) - 1; i > 0; i-- {
		jBig, err := rand.Int(rand.Reader, big.NewInt(int64(i+1)))
		if err != nil {
			return 0, err
		}
		j := int(jBig.Int64())
		pool[i], pool[j] = pool[j], pool[i]
	}

	loc, _ := time.LoadLocation("Asia/Taipei")
	wonTime := time.Now().In(loc).Format("15:04:05")
	picked := pool[:n]

	pub := make([]map[string]string, 0, len(picked))
	for _, p := range picked {
		_, err := tx.Exec(ctx, `
			INSERT INTO winners (is_test, participant_emp_id, prize_id, prize_name, draw_type, company, dept, name, english, won_time, status)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, '有效')
		`, testMode, p.empID, prizeID, prizeName, cat, p.company, p.dept, p.name, p.english, wonTime)
		if err != nil {
			return 0, err
		}
		pub = append(pub, map[string]string{"dept": p.dept, "name": p.name, "english": p.english})
	}

	b, _ := json.Marshal(pub)
	evID := fmt.Sprintf("%d", time.Now().UnixMilli())
	if _, err := tx.Exec(ctx, `INSERT INTO draw_events (is_test, event_id, title, payload) VALUES ($1, $2, $3, $4::jsonb)`, testMode, evID, prizeName, string(b)); err != nil {
		return 0, err
	}
	if screenMode != "draw" {
		_, _ = tx.Exec(ctx, `UPDATE app_settings SET screen_mode = 'draw', updated_at = NOW() WHERE id = 1`)
	}
	return len(picked), nil
}

func (s *Server) handleDraw(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if s.getRole(ctx, r.Header.Get("X-Password")) == "" {
		writeJSON(w, 401, map[string]any{"error": "需要主持人密碼"})
		return
	}
	var in drawInput
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeErr(w, badReq{"請求格式錯誤"})
		return
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		writeErr(w, err)
		return
	}
	defer tx.Rollback(ctx)

	var testMode bool
	var screenMode string
	if err := tx.QueryRow(ctx, `SELECT test_mode, screen_mode FROM app_settings WHERE id = 1 FOR UPDATE`).Scan(&testMode, &screenMode); err != nil {
		writeErr(w, err)
		return
	}
	cnt, err := execDrawTx(ctx, tx, testMode, screenMode, in)
	if err != nil {
		writeErr(w, err)
		return
	}
	if err := tx.Commit(ctx); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true, "count": cnt})
}

func (s *Server) handleScreen(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if s.getRole(ctx, r.Header.Get("X-Password")) == "" {
		writeJSON(w, 401, map[string]any{"error": "需要主持人密碼"})
		return
	}
	var body struct{ Mode string `json:"mode"` }
	_ = json.NewDecoder(r.Body).Decode(&body)
	if body.Mode != "opening" && body.Mode != "draw" && body.Mode != "closing" {
		writeErr(w, badReq{"無效的畫面模式"})
		return
	}
	if _, err := s.db.Exec(ctx, `UPDATE app_settings SET screen_mode = $1, updated_at = NOW() WHERE id = 1`, body.Mode); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

func (s *Server) handleSettings(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if s.getRole(ctx, r.Header.Get("X-Password")) != "admin" {
		writeJSON(w, 401, map[string]any{"error": "需要管理員密碼"})
		return
	}
	var body struct {
		OpeningURL *string           `json:"openingUrl"`
		ClosingURL *string           `json:"closingUrl"`
		TestMode   *bool             `json:"testMode"`
		Titles     map[string]string `json:"titles"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)

	tx, err := s.db.Begin(ctx)
	if err != nil {
		writeErr(w, err)
		return
	}
	defer tx.Rollback(ctx)

	var curTest bool
	if err := tx.QueryRow(ctx, `SELECT test_mode FROM app_settings WHERE id = 1 FOR UPDATE`).Scan(&curTest); err != nil {
		writeErr(w, err)
		return
	}
	if body.OpeningURL != nil {
		_, _ = tx.Exec(ctx, `UPDATE app_settings SET opening_url = $1 WHERE id = 1`, strings.TrimSpace(*body.OpeningURL))
	}
	if body.ClosingURL != nil {
		_, _ = tx.Exec(ctx, `UPDATE app_settings SET closing_url = $1 WHERE id = 1`, strings.TrimSpace(*body.ClosingURL))
	}
	if body.TestMode != nil {
		if curTest && !*body.TestMode {
			_, _ = tx.Exec(ctx, `DELETE FROM winners WHERE is_test = TRUE`)
		}
		_, _ = tx.Exec(ctx, `UPDATE app_settings SET test_mode = $1 WHERE id = 1`, *body.TestMode)
	}
	if body.Titles != nil {
		b, _ := json.Marshal(body.Titles)
		_, _ = tx.Exec(ctx, `UPDATE app_settings SET titles = $1::jsonb WHERE id = 1`, string(b))
	}
	_, _ = tx.Exec(ctx, `UPDATE app_settings SET updated_at = NOW() WHERE id = 1`)
	if err := tx.Commit(ctx); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

func (s *Server) handlePassword(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if s.getRole(ctx, r.Header.Get("X-Password")) != "admin" {
		writeJSON(w, 401, map[string]any{"error": "需要管理員密碼"})
		return
	}
	var body struct {
		AdminPassword string `json:"adminPassword"`
		HostPassword  string `json:"hostPassword"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	adm := strings.TrimSpace(body.AdminPassword)
	hst := strings.TrimSpace(body.HostPassword)
	if adm == "" && hst == "" {
		writeErr(w, badReq{"請至少填一個新密碼"})
		return
	}
	if (adm != "" && len(adm) < 4) || (hst != "" && len(hst) < 4) {
		writeErr(w, badReq{"密碼至少 4 碼"})
		return
	}
	if adm != "" {
		_, _ = s.db.Exec(ctx, `UPDATE app_settings SET admin_password = $1 WHERE id = 1`, adm)
	}
	if hst != "" {
		_, _ = s.db.Exec(ctx, `UPDATE app_settings SET host_password = $1 WHERE id = 1`, hst)
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

func (s *Server) handleImport(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if s.getRole(ctx, r.Header.Get("X-Password")) != "admin" {
		writeJSON(w, 401, map[string]any{"error": "需要管理員密碼"})
		return
	}
	var body struct {
		Kind string `json:"kind"`
		Rows []struct {
			ID        string `json:"id"`
			Company   string `json:"company"`
			Dept      string `json:"dept"`
			Name      string `json:"name"`
			English   string `json:"english"`
			PrizeName string `json:"prizeName"`
			Count     int    `json:"count"`
		} `json:"rows"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, badReq{"格式錯誤"})
		return
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		writeErr(w, err)
		return
	}
	defer tx.Rollback(ctx)

	var testMode bool
	_ = tx.QueryRow(ctx, `SELECT test_mode FROM app_settings WHERE id = 1`).Scan(&testMode)

	if body.Kind == "participants" {
		_, _ = tx.Exec(ctx, `DELETE FROM participants WHERE is_test = $1`, testMode)
		for _, item := range body.Rows {
			_, err := tx.Exec(ctx, `
				INSERT INTO participants (is_test, emp_id, company, dept, name, english)
				VALUES ($1, $2, $3, $4, $5, $6)
			`, testMode, item.ID, item.Company, item.Dept, item.Name, item.English)
			if err != nil {
				writeErr(w, err)
				return
			}
		}
	} else if body.Kind == "prizes" {
		_, _ = tx.Exec(ctx, `DELETE FROM prizes WHERE is_test = $1`, testMode)
		for _, item := range body.Rows {
			cnt := item.Count
			if cnt < 1 {
				cnt = 1
			}
			_, err := tx.Exec(ctx, `
				INSERT INTO prizes (is_test, prize_id, prize_name, quota)
				VALUES ($1, $2, $3, $4)
			`, testMode, item.ID, item.PrizeName, cnt)
			if err != nil {
				writeErr(w, err)
				return
			}
		}
	} else {
		writeErr(w, badReq{"未知的匯入類型"})
		return
	}
	if err := tx.Commit(ctx); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true, "count": len(body.Rows)})
}

func (s *Server) handleForfeit(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if s.getRole(ctx, r.Header.Get("X-Password")) != "admin" {
		writeJSON(w, 401, map[string]any{"error": "需要管理員密碼"})
		return
	}
	var body struct{ RowID int64 `json:"rowId"` }
	_ = json.NewDecoder(r.Body).Decode(&body)

	tx, err := s.db.Begin(ctx)
	if err != nil {
		writeErr(w, err)
		return
	}
	defer tx.Rollback(ctx)

	var testMode bool
	var screenMode string
	_ = tx.QueryRow(ctx, `SELECT test_mode, screen_mode FROM app_settings WHERE id = 1 FOR UPDATE`).Scan(&testMode, &screenMode)

	var prizeID, prizeName, drawType, status string
	err = tx.QueryRow(ctx, `SELECT prize_id, prize_name, draw_type, status FROM winners WHERE id = $1 AND is_test = $2`, body.RowID, testMode).Scan(&prizeID, &prizeName, &drawType, &status)
	if err != nil {
		writeErr(w, badReq{"找不到該中獎紀錄"})
		return
	}
	if status == "棄權" {
		writeErr(w, badReq{"此得獎者已棄權"})
		return
	}
	_, _ = tx.Exec(ctx, `UPDATE winners SET status = '棄權' WHERE id = $1`, body.RowID)

	drawTypeReq := "NORMAL"
	if drawType == "加碼獎" {
		drawTypeReq = "EXTRA"
	}
	refilled, err := execDrawTx(ctx, tx, testMode, screenMode, drawInput{
		Type: drawTypeReq, PrizeID: prizeID, Title: prizeName, Count: 1,
	})
	if err != nil {
		_ = tx.Commit(ctx)
		writeJSON(w, 200, map[string]any{"ok": true, "refilled": 0, "note": err.Error()})
		return
	}
	if err := tx.Commit(ctx); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true, "refilled": refilled})
}

func (s *Server) handleEditWinner(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if s.getRole(ctx, r.Header.Get("X-Password")) != "admin" {
		writeJSON(w, 401, map[string]any{"error": "需要管理員密碼"})
		return
	}
	var body struct {
		RowID     int64  `json:"rowId"`
		PrizeName string `json:"prizeName"`
		All       bool   `json:"all"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	nm := strings.TrimSpace(body.PrizeName)
	if nm == "" {
		writeErr(w, badReq{"名稱不可空白"})
		return
	}
	var testMode bool
	_ = s.db.QueryRow(ctx, `SELECT test_mode FROM app_settings WHERE id = 1`).Scan(&testMode)

	var oldName, prizeID string
	if err := s.db.QueryRow(ctx, `SELECT prize_name, prize_id FROM winners WHERE id = $1 AND is_test = $2`, body.RowID, testMode).Scan(&oldName, &prizeID); err != nil {
		writeErr(w, badReq{"找不到紀錄"})
		return
	}
	if prizeID != "EXTRA" {
		writeErr(w, badReq{"只能修改加碼獎"})
		return
	}
	if body.All {
		_, _ = s.db.Exec(ctx, `UPDATE winners SET prize_name = $1 WHERE is_test = $2 AND prize_id = 'EXTRA' AND prize_name = $3`, nm, testMode, oldName)
	} else {
		_, _ = s.db.Exec(ctx, `UPDATE winners SET prize_name = $1 WHERE id = $2`, nm, body.RowID)
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

func (s *Server) handleDeleteWinner(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if s.getRole(ctx, r.Header.Get("X-Password")) != "admin" {
		writeJSON(w, 401, map[string]any{"error": "需要管理員密碼"})
		return
	}
	var body struct{ RowID int64 `json:"rowId"` }
	_ = json.NewDecoder(r.Body).Decode(&body)

	var testMode bool
	_ = s.db.QueryRow(ctx, `SELECT test_mode FROM app_settings WHERE id = 1`).Scan(&testMode)
	var prizeID string
	if err := s.db.QueryRow(ctx, `SELECT prize_id FROM winners WHERE id = $1 AND is_test = $2`, body.RowID, testMode).Scan(&prizeID); err != nil {
		writeErr(w, badReq{"找不到紀錄"})
		return
	}
	if prizeID != "EXTRA" {
		writeErr(w, badReq{"只能刪除加碼獎"})
		return
	}
	_, _ = s.db.Exec(ctx, `DELETE FROM winners WHERE id = $1`, body.RowID)
	writeJSON(w, 200, map[string]any{"ok": true})
}

func (s *Server) handleClearTest(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if s.getRole(ctx, r.Header.Get("X-Password")) != "admin" {
		writeJSON(w, 401, map[string]any{"error": "需要管理員密碼"})
		return
	}
	_, err := s.db.Exec(ctx, `DELETE FROM winners WHERE is_test = TRUE`)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

func (s *Server) handleReset(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if s.getRole(ctx, r.Header.Get("X-Password")) != "admin" {
		writeJSON(w, 401, map[string]any{"error": "需要管理員密碼"})
		return
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		writeErr(w, err)
		return
	}
	defer tx.Rollback(ctx)

	var testMode bool
	_ = tx.QueryRow(ctx, `SELECT test_mode FROM app_settings WHERE id = 1`).Scan(&testMode)
	_, _ = tx.Exec(ctx, `DELETE FROM winners WHERE is_test = $1`, testMode)
	_, _ = tx.Exec(ctx, `DELETE FROM participants WHERE is_test = $1`, testMode)
	_, _ = tx.Exec(ctx, `DELETE FROM prizes WHERE is_test = $1`, testMode)
	_, _ = tx.Exec(ctx, `DELETE FROM draw_events WHERE is_test = $1`, testMode)
	_, _ = tx.Exec(ctx, `UPDATE app_settings SET screen_mode = 'opening', updated_at = NOW() WHERE id = 1`)

	if err := tx.Commit(ctx); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}
