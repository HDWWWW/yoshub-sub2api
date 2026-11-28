//go:build unit

package admin

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/pkg/adminaccess"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type refillUnblockStore struct {
	raw    string
	writes int
}

func (s *refillUnblockStore) Read(context.Context) (string, error) { return s.raw, nil }
func (s *refillUnblockStore) WithLock(_ context.Context, fn func(string, func(string) error) error) error {
	return fn(s.raw, func(raw string) error { s.raw = raw; s.writes++; return nil })
}

func TestRefillReleaseSchedulingHandler(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, tc := range []struct {
		name, body, query string
		restricted        bool
		status            int
	}{
		{"confirmed", `{"confirm_continue":true}`, "", false, 200},
		{"unconfirmed", `{}`, "", false, 400},
		{"refused", `{"confirm_continue":false}`, "", false, 400},
		{"bad group", `{"confirm_continue":true}`, "?group_id=-1", false, 400},
		{"restricted", `{"confirm_continue":true}`, "", true, 403},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &refillUnblockStore{raw: `{"jobs":[{"id":"local","provider":"558669","supplier_id":"remote","status":"review","price":75,"billing_status":"reserved"}]}`}
			h := &AccountHandler{accountRefill: service.NewAccountRefillService(store, nil, nil, nil, nil, nil, nil)}
			router := gin.New()
			router.POST("/jobs/:job_id/release-scheduling", h.ReleaseAccountRefillScheduling)
			req := httptest.NewRequest(http.MethodPost, "/jobs/local/release-scheduling"+tc.query, strings.NewReader(tc.body))
			req.Header.Set("Content-Type", "application/json")
			if tc.restricted {
				req = req.WithContext(adminaccess.WithPrincipal(req.Context(), &adminaccess.Principal{KeyID: "restricted"}))
			}
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			require.Equal(t, tc.status, rec.Code, rec.Body.String())
			if tc.status == 200 {
				require.Equal(t, 1, store.writes)
				require.Contains(t, store.raw, `"scheduling_released_at"`)
				require.Contains(t, store.raw, `"status":"review"`)
				require.Contains(t, store.raw, `"billing_status":"reserved"`)
			} else {
				require.Zero(t, store.writes)
			}
		})
	}
}
