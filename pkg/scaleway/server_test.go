package scaleway

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	block "github.com/scaleway/scaleway-sdk-go/api/block/v1"
	instance "github.com/scaleway/scaleway-sdk-go/api/instance/v1"
	"github.com/scaleway/scaleway-sdk-go/scw"
)

func TestParseProviderID(t *testing.T) {
	cases := []struct {
		in       string
		zone, id string
		wantErr  bool
	}{
		{in: "scaleway://instance/fr-par-1/abc", zone: "fr-par-1", id: "abc"},
		{in: "scaleway://instances/nl-ams-2/def", zone: "nl-ams-2", id: "def"},
		{in: "aws:///us-east-1a/i-123", wantErr: true},
		{in: "scaleway://instance/fr-par-1", wantErr: true},
		{in: "scaleway://pool/fr-par-1/abc", wantErr: true},
		{in: "scaleway://instance/fr-par-1/", wantErr: true},
		{in: "", wantErr: true},
	}
	for _, c := range cases {
		zone, id, err := ParseProviderID(c.in)
		if c.wantErr {
			if err == nil {
				t.Errorf("%q: expected an error", c.in)
			}
			continue
		}
		if err != nil || string(zone) != c.zone || id != c.id {
			t.Errorf("%q: got (%s, %s, %v), want (%s, %s)", c.in, zone, id, err, c.zone, c.id)
		}
	}
}

// fakeScaleway is a minimal Instance + Block API server.
type fakeScaleway struct {
	mu       sync.Mutex
	state    string // "" = server gone
	requests []string
	// volumeBusy makes the first N volume deletions fail with 412.
	volumeBusy int
	// localRoot gives the server an l_ssd root volume and an l_ssd data
	// volume instead of the sbs ones.
	localRoot bool
}

func (f *fakeScaleway) handler(t *testing.T) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.requests = append(f.requests, r.Method+" "+r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		notFound := func() {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"type":"not_found","message":"resource is not found"}`))
		}
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/servers/srv-1"):
			if f.state == "" {
				notFound()
				return
			}
			if f.localRoot {
				_, _ = w.Write([]byte(`{"server":{"id":"srv-1","zone":"fr-par-1","state":"` + f.state + `",
				"volumes":{"0":{"id":"vol-local-root","volume_type":"l_ssd","boot":true},"1":{"id":"vol-local-data","volume_type":"l_ssd","boot":false}},
				"public_ips":[]}}`))
				return
			}
			_, _ = w.Write([]byte(`{"server":{"id":"srv-1","zone":"fr-par-1","state":"` + f.state + `",
				"tags":["kapsule=cluster-1","pool=pool-1","karpenter-managed"],
				"volumes":{"0":{"id":"vol-root","volume_type":"sbs_volume","boot":true},"1":{"id":"vol-pv","volume_type":"sbs_volume","boot":false}},
				"public_ips":[{"id":"ip-flex","dynamic":false},{"id":"ip-dyn","dynamic":true}]}}`))
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/servers/srv-1/detach-volume"):
			_, _ = w.Write([]byte(`{"server":{"id":"srv-1"}}`))
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/servers"):
			if r.URL.Query().Get("tags") != "kapsule=cluster-1,karpenter-managed" {
				t.Errorf("unexpected tags filter %q", r.URL.Query().Get("tags"))
			}
			if strings.Contains(r.URL.Path, "/fr-par-1/") {
				_, _ = w.Write([]byte(`{"total_count":1,"servers":[{"id":"srv-1","zone":"fr-par-1","state":"running","tags":["kapsule=cluster-1","pool=pool-1"],"creation_date":"2026-11-29T06:46:00Z"}]}`))
				return
			}
			_, _ = w.Write([]byte(`{"total_count":0,"servers":[]}`))
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/servers/srv-1/action"):
			f.state = "" // terminate: gone right away in this fake
			_, _ = w.Write([]byte(`{"task":{"id":"t-1","status":"pending"}}`))
		case r.Method == http.MethodDelete && strings.HasSuffix(r.URL.Path, "/servers/srv-1"):
			f.state = ""
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodDelete && strings.Contains(r.URL.Path, "/block/v1/zones/fr-par-1/volumes/"):
			if f.volumeBusy > 0 {
				f.volumeBusy--
				w.WriteHeader(http.StatusPreconditionFailed)
				_, _ = w.Write([]byte(`{"type":"precondition_failed","precondition":"resource_still_in_use","message":"volume in use"}`))
				return
			}
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodDelete && strings.HasSuffix(r.URL.Path, "/instance/v1/zones/fr-par-1/volumes/vol-local-root"):
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodDelete && strings.HasSuffix(r.URL.Path, "/ips/ip-flex"):
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusTeapot)
		}
	}
}

func (f *fakeScaleway) saw(req string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, r := range f.requests {
		if r == req {
			return true
		}
	}
	return false
}

func newServerClientForTest(t *testing.T, f *fakeScaleway) *ServerClient {
	t.Helper()
	srv := httptest.NewServer(f.handler(t))
	t.Cleanup(srv.Close)
	scwClient, err := scw.NewClient(
		scw.WithAuth("SCW0000000000000FAKE", "00000000-0000-4000-8000-000000000000"),
		scw.WithDefaultProjectID("00000000-0000-4000-8000-000000000000"),
		scw.WithAPIURL(srv.URL),
	)
	if err != nil {
		t.Fatalf("scw.NewClient: %v", err)
	}
	return &ServerClient{
		instance:     instance.NewAPI(scwClient),
		block:        block.NewAPI(scwClient),
		zones:        scw.RegionFrPar.GetZones(),
		pollInterval: time.Millisecond,
		goneTimeout:  2 * time.Second,
		pending:      map[string]pendingCleanup{},
	}
}

func TestTerminateServer_RunningDeletesServerRootVolumeAndFlexibleIPs(t *testing.T) {
	f := &fakeScaleway{state: "running", volumeBusy: 2}
	c := newServerClientForTest(t, f)
	if err := c.TerminateServer(context.Background(), "fr-par-1", "srv-1"); err != nil {
		t.Fatalf("TerminateServer: %v", err)
	}
	for _, want := range []string{
		"POST /instance/v1/zones/fr-par-1/servers/srv-1/detach-volume",
		"POST /instance/v1/zones/fr-par-1/servers/srv-1/action",
		"DELETE /block/v1/zones/fr-par-1/volumes/vol-root",
		"DELETE /instance/v1/zones/fr-par-1/ips/ip-flex",
	} {
		if !f.saw(want) {
			t.Errorf("missing request %q, got %v", want, f.requests)
		}
	}
	if f.saw("DELETE /instance/v1/zones/fr-par-1/ips/ip-dyn") {
		t.Errorf("dynamic IPs go with the server, got %v", f.requests)
	}
}

// A PersistentVolume attached to the node must survive: detached, never
// deleted.
func TestTerminateServer_NeverDeletesDataVolumes(t *testing.T) {
	f := &fakeScaleway{state: "running"}
	c := newServerClientForTest(t, f)
	if err := c.TerminateServer(context.Background(), "fr-par-1", "srv-1"); err != nil {
		t.Fatalf("TerminateServer: %v", err)
	}
	if f.saw("DELETE /block/v1/zones/fr-par-1/volumes/vol-pv") {
		t.Fatalf("a data volume (PV) must never be deleted, got %v", f.requests)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	detach, terminate := -1, -1
	for i, r := range f.requests {
		switch r {
		case "POST /instance/v1/zones/fr-par-1/servers/srv-1/detach-volume":
			detach = i
		case "POST /instance/v1/zones/fr-par-1/servers/srv-1/action":
			terminate = i
		}
	}
	if detach < 0 || terminate < 0 || detach > terminate {
		t.Fatalf("data volumes must be detached before the terminate action, got %v", f.requests)
	}
}

// The server disappears but the root volume stays busy past the timeout:
// a retry (server already gone) must still delete the root volume.
func TestTerminateServer_RetryDeletesRootVolumeOfGoneServer(t *testing.T) {
	f := &fakeScaleway{state: "running", volumeBusy: 1 << 20}
	c := newServerClientForTest(t, f)
	c.goneTimeout = 20 * time.Millisecond
	if err := c.TerminateServer(context.Background(), "fr-par-1", "srv-1"); err == nil {
		t.Fatal("expected an error while the root volume is busy")
	}
	f.mu.Lock()
	f.volumeBusy = 0
	f.mu.Unlock()
	if err := c.TerminateServer(context.Background(), "fr-par-1", "srv-1"); err != nil {
		t.Fatalf("retry must finish the cleanup, got %v", err)
	}
	if err := c.TerminateServer(context.Background(), "fr-par-1", "srv-1"); err != nil {
		t.Fatalf("third call on a fully cleaned server must be a no-op, got %v", err)
	}
}

func TestListServers_FiltersByTagsAcrossZones(t *testing.T) {
	c := newServerClientForTest(t, &fakeScaleway{state: "running"})
	srvs, err := c.ListServers(context.Background(), "kapsule=cluster-1", "karpenter-managed")
	if err != nil {
		t.Fatalf("ListServers: %v", err)
	}
	if len(srvs) != 1 || srvs[0].Tag(KapsulePoolTagPrefix) != "pool-1" || srvs[0].CreatedAt.IsZero() ||
		srvs[0].ProviderID() != "scaleway://instance/fr-par-1/srv-1" {
		t.Fatalf("unexpected servers %+v", srvs)
	}
}

func TestTerminateServer_StoppedInPlaceUsesTerminate(t *testing.T) {
	f := &fakeScaleway{state: "stopped in place"}
	c := newServerClientForTest(t, f)
	if err := c.TerminateServer(context.Background(), "fr-par-1", "srv-1"); err != nil {
		t.Fatalf("TerminateServer: %v", err)
	}
	if !f.saw("POST /instance/v1/zones/fr-par-1/servers/srv-1/action") {
		t.Fatalf("expected the terminate action, got %v", f.requests)
	}
}

func TestTerminateServer_StoppedUsesDeleteServer(t *testing.T) {
	f := &fakeScaleway{state: "stopped"}
	c := newServerClientForTest(t, f)
	if err := c.TerminateServer(context.Background(), "fr-par-1", "srv-1"); err != nil {
		t.Fatalf("TerminateServer: %v", err)
	}
	if !f.saw("DELETE /instance/v1/zones/fr-par-1/servers/srv-1") {
		t.Fatalf("expected DeleteServer, got %v", f.requests)
	}
}

func TestTerminateServer_AlreadyGoneIsNoop(t *testing.T) {
	f := &fakeScaleway{state: ""}
	c := newServerClientForTest(t, f)
	if err := c.TerminateServer(context.Background(), "fr-par-1", "srv-1"); err != nil {
		t.Fatalf("TerminateServer on a gone server must succeed, got %v", err)
	}
	if len(f.requests) != 1 {
		t.Fatalf("expected a single GetServer, got %v", f.requests)
	}
}

func TestTerminateServer_StartingIsRetryable(t *testing.T) {
	f := &fakeScaleway{state: "starting"}
	c := newServerClientForTest(t, f)
	err := c.TerminateServer(context.Background(), "fr-par-1", "srv-1")
	if err == nil || !IsRetryable(err) {
		t.Fatalf("a starting server must give a retryable error, got %v", err)
	}
}

func TestGetServer_NotFound(t *testing.T) {
	c := newServerClientForTest(t, &fakeScaleway{state: ""})
	_, err := c.GetServer(context.Background(), "fr-par-1", "srv-1")
	if !errors.Is(err, ErrServerNotFound) {
		t.Fatalf("expected ErrServerNotFound, got %v", err)
	}
}

func TestGetPool_NotFound(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"type":"not_found","message":"pool not found"}`))
	}))
	defer srv.Close()
	c := newKapsuleClientForTest(t, srv)
	_, err := c.GetPool(context.Background(), "pool-gone")
	if !errors.Is(err, ErrPoolNotFound) {
		t.Fatalf("expected ErrPoolNotFound, got %v", err)
	}
}

func TestGetPool_MapsStatusAndDates(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"pool-1","status":"deleting","node_type":"pro2_xxs","zone":"fr-par-1","size":1,
			"tags":["karpenter-managed","nodeclaim=nc-1"],
			"created_at":"2026-11-29T06:46:00Z","updated_at":"2026-11-29T06:51:00Z"}`))
	}))
	defer srv.Close()
	c := newKapsuleClientForTest(t, srv)
	p, err := c.GetPool(context.Background(), "pool-1")
	if err != nil {
		t.Fatalf("GetPool: %v", err)
	}
	if p.Status != "deleting" || p.NodeClaim != "nc-1" || p.UpdatedAt.IsZero() || p.CreatedAt.IsZero() {
		t.Fatalf("unexpected pool %+v", p)
	}
	now := time.Date(2026, 11, 29, 7, 6, 0, 0, time.UTC)
	if got := p.Since(now); got != 15*time.Minute {
		t.Fatalf("Since = %s, want 15m (from updated_at)", got)
	}
}

// Review finding: a stopped server is deleted with DeleteServer, which keeps
// its volumes; a local root volume must be deleted through the Instance API.
// A local data volume cannot be detached and must not block the deletion.
func TestTerminateServer_StoppedWithLocalRootDeletesIt(t *testing.T) {
	f := &fakeScaleway{state: "stopped", localRoot: true}
	c := newServerClientForTest(t, f)
	if err := c.TerminateServer(context.Background(), "fr-par-1", "srv-1"); err != nil {
		t.Fatalf("TerminateServer: %v", err)
	}
	if !f.saw("DELETE /instance/v1/zones/fr-par-1/volumes/vol-local-root") {
		t.Fatalf("local root volume must be deleted, got %v", f.requests)
	}
	if f.saw("POST /instance/v1/zones/fr-par-1/servers/srv-1/detach-volume") {
		t.Fatalf("local data volumes cannot be detached, got %v", f.requests)
	}
}
