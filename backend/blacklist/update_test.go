package blacklist

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"goaway/backend/database"
	"goaway/backend/domain"

	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// newUpdateTestService loads one list ("Ads") from a server whose body and status the test controls.
func newUpdateTestService(t *testing.T) (s *Service, db *gorm.DB, url string, body *atomic.Value, status *atomic.Int32, hits *atomic.Int32) {
	t.Helper()
	body, status, hits = &atomic.Value{}, &atomic.Int32{}, &atomic.Int32{}
	body.Store("0.0.0.0 ads.example.com\n0.0.0.0 tracker.example.org")
	status.Store(http.StatusOK)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(int(status.Load()))
		_, _ = fmt.Fprintln(w, body.Load())
	}))
	t.Cleanup(srv.Close)

	db, err := gorm.Open(sqlite.Open("file:"+t.TempDir()+"/t.db"), &gorm.Config{TranslateError: true})
	require.NoError(t, err)
	require.NoError(t, database.AutoMigrate(db))

	s = &Service{
		repository:   NewRepository(db),
		httpClient:   srv.Client(),
		matcher:      domain.NewMatcher(),
		blocklistURL: []BlocklistSource{{Name: "Ads", URL: srv.URL}},
		config:       Config{UpdateInterval: 50 * time.Millisecond, BatchSize: defaultBatchSize},
	}
	require.NoError(t, s.FetchAndLoadHosts(t.Context(), srv.URL, "Ads"))
	return s, db, srv.URL, body, status, hits
}

func requireAds(t *testing.T, s *Service, want ...string) {
	t.Helper()
	domains, _, err := s.FetchDBHostsList(context.Background(), "Ads")
	require.NoError(t, err)
	require.ElementsMatch(t, want, domains)
}

func TestAutomaticUpdateKeepsListOnHTTPError(t *testing.T) {
	s, _, _, body, status, hits := newUpdateTestService(t)
	body.Store("503 Service Unavailable")
	status.Store(http.StatusServiceUnavailable)
	hits.Store(0)

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { s.ScheduleAutomaticListUpdates(ctx); close(done) }()
	require.Eventually(t, func() bool { return hits.Load() >= 3 }, 5*time.Second, 10*time.Millisecond)
	cancel()
	<-done

	requireAds(t, s, "ads.example.com", "tracker.example.org")
}

func TestUpdateListReplacesDomainsAndKeepsSource(t *testing.T) {
	s, db, url, body, _, _ := newUpdateTestService(t)
	require.NoError(t, db.Model(&database.Source{}).Where("name = ?", "Ads").
		Updates(map[string]any{"active": false, "category": "ads"}).Error)
	var before, after database.Source
	require.NoError(t, db.First(&before, "name = ?", "Ads").Error)

	body.Store("0.0.0.0 ads.example.com\n0.0.0.0 new.example.net")
	require.NoError(t, s.UpdateList(t.Context(), "Ads", url))

	requireAds(t, s, "ads.example.com", "new.example.net")
	require.NoError(t, db.First(&after, "name = ?", "Ads").Error)
	require.Equal(t, before.ID, after.ID)
	require.False(t, after.Active, "updating must not re-enable a disabled list")
	require.Equal(t, "ads", after.Category)
	require.True(t, after.LastUpdated.After(before.LastUpdated))
}

func TestUpdateListKeepsListWhenDownloadOrInsertFails(t *testing.T) {
	s, db, url, body, status, _ := newUpdateTestService(t)

	status.Store(http.StatusNotFound)
	require.Error(t, s.UpdateList(t.Context(), "Ads", url))
	requireAds(t, s, "ads.example.com", "tracker.example.org")

	status.Store(http.StatusOK)
	body.Store("0.0.0.0 new.example.net")
	require.NoError(t, db.Callback().Create().Before("gorm:create").Register("test:fail", func(tx *gorm.DB) {
		_ = tx.AddError(errors.New("disk full"))
	}))
	require.ErrorContains(t, s.UpdateList(t.Context(), "Ads", url), "disk full")
	requireAds(t, s, "ads.example.com", "tracker.example.org")
}
