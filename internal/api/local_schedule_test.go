package api

import (
	"bytes"
	"context"
	"github.com/gin-gonic/gin"
	"github.com/ppxb/miyabi/internal/library"
	"net/http"
	"net/http/httptest"
	"testing"
)

type scheduleFake struct{ cfg library.LocalScanSchedule }

func (s *scheduleFake) Config(context.Context) (library.LocalScanSchedule, error) { return s.cfg, nil }
func (s *scheduleFake) Update(_ context.Context, cfg library.LocalScanSchedule) error {
	s.cfg = cfg
	return nil
}
func TestLocalScanSettingsPageAndSave(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	s := &scheduleFake{}
	r.GET("/local-scan-settings", localSchedulePage)
	r.GET("/api/settings/local-scan", localScheduleGet(s))
	r.PUT("/api/settings/local-scan", localSchedulePut(s))
	for _, url := range []string{"/local-scan-settings", "/api/settings/local-scan"} {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest("GET", url, nil))
		if w.Code != 200 && w.Code != 307 {
			t.Fatal(w.Code)
		}
	}
	req := httptest.NewRequest(http.MethodPut, "/api/settings/local-scan", bytes.NewBufferString(`{"enabled":true,"interval_minutes":15}`))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != 200 || s.cfg.IntervalMinutes != 15 || !s.cfg.Enabled {
		t.Fatalf("save: %d %+v", w.Code, s.cfg)
	}
}
