package link

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/mx-space/core/internal/middleware"
	"github.com/mx-space/core/internal/models"
	"gorm.io/driver/mysql"
	"gorm.io/gorm"
)

type capturedQuery struct {
	sql  string
	vars []interface{}
	hits int
}

func dryRunLinkService(t *testing.T) (*Service, *capturedQuery) {
	t.Helper()
	db, err := gorm.Open(mysql.New(mysql.Config{DSN: "u:p@tcp(127.0.0.1:1)/x", SkipInitializeWithVersion: true}), &gorm.Config{
		DryRun: true, DisableAutomaticPing: true, SkipDefaultTransaction: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	captured := &capturedQuery{}
	if err := db.Callback().Query().After("gorm:query").Register("test:capture", func(tx *gorm.DB) {
		captured.sql = tx.Statement.SQL.String()
		captured.vars = tx.Statement.Vars
		captured.hits++
	}); err != nil {
		t.Fatal(err)
	}
	return NewService(db), captured
}

func serveLinkRoute(t *testing.T, svc *Service, path, query string, admin bool) *httptest.ResponseRecorder {
	t.Helper()
	gin.SetMode(gin.TestMode)
	r := gin.New()
	h := &Handler{svc: svc}
	handlers := map[string]gin.HandlerFunc{"/links": h.list, "/links/all": h.listAll}
	r.GET(path, func(c *gin.Context) {
		if admin {
			c.Set(middleware.ContextKeyUserID, "owner")
		}
		handlers[path](c)
	})
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path+query, nil))
	return w
}

func serveListAll(t *testing.T, svc *Service, query string, admin bool) *httptest.ResponseRecorder {
	t.Helper()
	return serveLinkRoute(t, svc, "/links/all", query, admin)
}

func serveList(t *testing.T, svc *Service, query string, admin bool) *httptest.ResponseRecorder {
	t.Helper()
	return serveLinkRoute(t, svc, "/links", query, admin)
}

func TestListAllWithoutStateExcludesHiddenStates(t *testing.T) {
	svc, captured := dryRunLinkService(t)

	w := serveListAll(t, svc, "", false)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", w.Code)
	}
	if !strings.Contains(captured.sql, "state NOT IN") {
		t.Fatalf("sql = %q, want hidden states excluded", captured.sql)
	}
}

func TestListAllFiltersByPublicState(t *testing.T) {
	svc, captured := dryRunLinkService(t)

	w := serveListAll(t, svc, "?state=0", false)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", w.Code)
	}
	if !strings.Contains(captured.sql, "state = ?") || strings.Contains(captured.sql, "NOT IN") {
		t.Fatalf("sql = %q, want single state filter", captured.sql)
	}
	if len(captured.vars) != 1 || captured.vars[0] != models.LinkPass {
		t.Fatalf("vars = %#v, want [LinkPass]", captured.vars)
	}
}

func TestListAllHidesNonPublicStateFromGuests(t *testing.T) {
	svc, captured := dryRunLinkService(t)

	w := serveListAll(t, svc, "?state=1", false)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", w.Code)
	}
	if captured.hits != 0 {
		t.Fatalf("query ran %d times, want none for guest hidden state", captured.hits)
	}
	if body := strings.TrimSpace(w.Body.String()); body != `{"data":[]}` {
		t.Fatalf("body = %s, want empty data", body)
	}
}

func TestListAllAllowsAdminToQueryHiddenState(t *testing.T) {
	svc, captured := dryRunLinkService(t)

	w := serveListAll(t, svc, "?state=1", true)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", w.Code)
	}
	if captured.hits != 1 || !strings.Contains(captured.sql, "state = ?") {
		t.Fatalf("sql = %q (hits %d), want admin state query", captured.sql, captured.hits)
	}
}

func TestListAllRejectsInvalidState(t *testing.T) {
	svc, captured := dryRunLinkService(t)

	w := serveListAll(t, svc, "?state=abc", false)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", w.Code)
	}
	if captured.hits != 0 {
		t.Fatalf("query ran %d times, want none", captured.hits)
	}
}

func TestListAllFiltersByStateAndType(t *testing.T) {
	svc, captured := dryRunLinkService(t)

	w := serveListAll(t, svc, "?state=0&type=0", false)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", w.Code)
	}
	if !strings.Contains(captured.sql, "state = ?") || !strings.Contains(captured.sql, "type = ?") {
		t.Fatalf("sql = %q, want state and type filters", captured.sql)
	}
	if len(captured.vars) != 2 || captured.vars[0] != models.LinkPass || captured.vars[1] != models.LinkTypeFriend {
		t.Fatalf("vars = %#v, want [LinkPass LinkTypeFriend]", captured.vars)
	}
}

func TestListAllTypeOnlyKeepsHiddenStatesExcluded(t *testing.T) {
	svc, captured := dryRunLinkService(t)

	w := serveListAll(t, svc, "?type=1", false)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", w.Code)
	}
	if !strings.Contains(captured.sql, "state NOT IN") || !strings.Contains(captured.sql, "type = ?") {
		t.Fatalf("sql = %q, want hidden states excluded plus type filter", captured.sql)
	}
}

func TestListAllRejectsInvalidType(t *testing.T) {
	svc, captured := dryRunLinkService(t)

	w := serveListAll(t, svc, "?type=friend", false)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", w.Code)
	}
	if captured.hits != 0 {
		t.Fatalf("query ran %d times, want none", captured.hits)
	}
}

func TestListGuestTypeFilterStaysOnPassedLinks(t *testing.T) {
	svc, captured := dryRunLinkService(t)

	w := serveList(t, svc, "?type=1", false)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", w.Code)
	}
	if !strings.Contains(captured.sql, "state = ?") || !strings.Contains(captured.sql, "type = ?") {
		t.Fatalf("sql = %q, want state and type filters", captured.sql)
	}
	if len(captured.vars) < 2 || captured.vars[0] != models.LinkPass || captured.vars[1] != models.LinkTypeCollection {
		t.Fatalf("vars = %#v, want LinkPass then LinkTypeCollection", captured.vars)
	}
}

func TestListAdminTypeFilterWithoutState(t *testing.T) {
	svc, captured := dryRunLinkService(t)

	w := serveList(t, svc, "?type=0", true)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", w.Code)
	}
	if strings.Contains(captured.sql, "state") || !strings.Contains(captured.sql, "type = ?") {
		t.Fatalf("sql = %q, want only type filter", captured.sql)
	}
}

func TestListRejectsInvalidFilters(t *testing.T) {
	for _, query := range []string{"?state=abc", "?type=friend"} {
		svc, captured := dryRunLinkService(t)

		w := serveList(t, svc, query, true)

		if w.Code != http.StatusBadRequest {
			t.Fatalf("%s: status = %d, want 400", query, w.Code)
		}
		if captured.hits != 0 {
			t.Fatalf("%s: query ran %d times, want none", query, captured.hits)
		}
	}
}
