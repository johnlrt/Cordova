package observability

import (
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// Regression test for INF-H3: missing backup timestamp must NOT report 0s age.
func TestBackupAgeMetricMissingRendersInf(t *testing.T) {
	m := &Metrics{}
	m.BackupAgeSeconds.Store(math.MaxInt64)

	rec := httptest.NewRecorder()
	m.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	body := rec.Body.String()
	if !strings.Contains(body, "cordova_backup_age_seconds +Inf") {
		t.Fatalf("expected cordova_backup_age_seconds +Inf in metrics output, got:\n%s", body)
	}
	if strings.Contains(body, "cordova_backup_age_seconds 0\n") {
		t.Fatalf("missing backup age must not render 0:\n%s", body)
	}
}
