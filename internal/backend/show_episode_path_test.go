package backend

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"
)

func newShowPathTestApp(t *testing.T, handler http.HandlerFunc) *App {
	t.Helper()
	origin := httptest.NewServer(handler)
	t.Cleanup(origin.Close)
	ids, err := NewIDStore(t.TempDir(), nil, "catalog")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ids.Close() })
	client := &UpstreamClient{ID: "catalog", UserID: "up", Online: true, AccessToken: "fixture",
		BaseURL: origin.URL, httpClient: origin.Client(), transport: http.DefaultTransport}
	return &App{IDStore: ids, Upstream: &UpstreamPool{clients: []*UpstreamClient{client}},
		ConfigStore: &ConfigStore{config: &Config{Upstream: []UpstreamConfig{{ID: client.ID}}}}}
}

func showPathRequest(path string) *http.Request {
	r := httptest.NewRequest(http.MethodGet, path, nil)
	ctx := &RequestContext{ProxyUser: &tokenInfo{Role: "admin"}}
	return r.WithContext(context.WithValue(r.Context(), requestContextKey{}, ctx))
}

func TestEpisodesSeasonInSeriesPath(t *testing.T) {
	var lookups atomic.Int32
	app := newShowPathTestApp(t, func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		switch r.URL.Path {
		case "/Users/up/Items/s2":
			lookups.Add(1)
			_, _ = io.WriteString(w, `{"Id":"s2","Type":"Season","SeriesId":"series"}`)
		case "/Items":
			if q.Get("Ids") != "series" {
				t.Error("unexpected series lookup")
			}
			_, _ = io.WriteString(w, `{"Items":[{"Id":"series","Type":"Series","Name":"Show"}]}`)
		case "/Shows/series/Episodes":
			if q.Get("SeasonId") != "s2" || q.Has("seasonId") || q.Get("UserId") != "up" {
				t.Errorf("wrong upstream filter: %v", q)
			}
			_, _ = io.WriteString(w, `{"Items":[{"Id":"ep","Type":"Episode","SeriesId":"series","SeasonId":"s2","ParentIndexNumber":2,"IndexNumber":1}],"TotalRecordCount":1}`)
		default:
			t.Errorf("unexpected lookup: %s", r.URL.Path)
			w.WriteHeader(404)
		}
	})
	series := app.IDStore.GetOrCreateVirtualID("series", "catalog")
	season := app.IDStore.GetOrCreateVirtualID("s2", "catalog")
	for _, tc := range []struct{ path, query string }{
		{season, "?SeasonId=" + season},
		{season, ""},
		{season, "?seasonId=" + season},
		{season, "?SeasonId=" + series},
		{series, "?SeasonId=" + season},
	} {
		r := showPathRequest("/Shows/" + tc.path + "/Episodes" + tc.query)
		r.SetPathValue("seriesId", tc.path)
		w := httptest.NewRecorder()
		app.handleShowsEpisodes(w, r)
		var got struct {
			Items            []struct{ SeriesId, SeasonId string }
			TotalRecordCount int
		}
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &got) != nil || got.TotalRecordCount != 1 || len(got.Items) != 1 || got.Items[0].SeriesId != series || got.Items[0].SeasonId != season {
			t.Fatalf("incorrect episode list %d: %s", w.Code, w.Body)
		}
	}
	if lookups.Load() != 1 {
		t.Fatalf("season metadata lookups=%d want 1", lookups.Load())
	}
}

func TestEpisodesIgnoreUnmappedCopy(t *testing.T) {
	app := newShowPathTestApp(t, func(w http.ResponseWriter, r *http.Request) { t.Error("unexpected lookup"); w.WriteHeader(404) })
	season := app.IDStore.GetOrCreateVirtualID("s2", "catalog")
	inst := seriesInstance{ServerID: "second", OriginalID: "other", Client: &UpstreamClient{ID: "second"}}
	_, skip, err := app.showInstanceQuery(context.Background(), nil, inst, []seriesInstance{inst}, url.Values{"SeasonId": {season}}, newCatalogRequestBudget())
	if err != nil || !skip {
		t.Fatalf("unmapped copy must not return all seasons: skip=%v error=%v", skip, err)
	}
}

func TestUserEpisodeContainerReadFailure(t *testing.T) {
	app := newShowPathTestApp(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	})
	parent := app.IDStore.GetOrCreateVirtualID("s2", "catalog")
	r := showPathRequest("/Users/viewer/Items?IncludeItemTypes=Episode&ParentId=" + parent)
	r.SetPathValue("userId", "viewer")
	w := httptest.NewRecorder()
	app.handleUserItems(w, r)
	if w.Code != http.StatusBadGateway {
		t.Fatalf("unconfirmed episode list must be retryable, got %d: %s", w.Code, w.Body)
	}
}

func TestGenericItemFallsBackOnlyForUnsupportedRoute(t *testing.T) {
	var scoped atomic.Int32
	app := newShowPathTestApp(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("UserId") != "up" {
			t.Error("wrong viewer")
		}
		switch r.URL.Path {
		case "/Items/s2":
			w.WriteHeader(404)
		case "/Items/denied":
			w.WriteHeader(403)
		case "/Users/up/Items/s2":
			scoped.Add(1)
			_, _ = io.WriteString(w, `{"Id":"s2","Type":"Season","SeriesId":"series"}`)
		default:
			t.Errorf("unexpected lookup: %s", r.URL.Path)
			w.WriteHeader(404)
		}
	})
	for _, id := range []string{"s2", "denied"} {
		vid := app.IDStore.GetOrCreateVirtualID(id, "catalog")
		r := showPathRequest("/Items/" + vid + "?userId=viewer")
		r.SetPathValue("itemId", vid)
		w := httptest.NewRecorder()
		app.handleItemByID(w, r)
		if (w.Code == 200) != (id == "s2") {
			t.Fatalf("detail %s: %d %s", id, w.Code, w.Body)
		}
	}
	if scoped.Load() != 1 {
		t.Fatalf("expected one user-scoped retry, got %d", scoped.Load())
	}
}
