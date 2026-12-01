// Package scaleway — ServerClient terminates the Instances behind Kapsule
// nodes when the K8s API cannot (pool stuck in "deleting").
package scaleway

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	block "github.com/scaleway/scaleway-sdk-go/api/block/v1"
	instance "github.com/scaleway/scaleway-sdk-go/api/instance/v1"
	"github.com/scaleway/scaleway-sdk-go/scw"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

// ErrServerNotFound is returned (wrapped) by GetServer when the Instance no
// longer exists.
var ErrServerNotFound = errors.New("instance not found")

// Kapsule tags its node Instances with these (observed on Kapsule 1.34):
// kapsule=<cluster-id>, pool=<pool-id>, node=<node-id>.
const (
	KapsuleClusterTagPrefix = "kapsule="
	KapsulePoolTagPrefix    = "pool="
)

// Server is a thin view of a Scaleway Instance.
type Server struct {
	ID        string
	Zone      scw.Zone
	State     instance.ServerState
	Tags      []string
	CreatedAt time.Time
	// BootVolumeID / BootVolumeLocal identify the root volume, deleted with
	// the server: a Block Storage volume (sbs_volume) through the Block API,
	// a local one (l_ssd) through the Instance API when the server was
	// deleted while stopped (the terminate action removes it itself).
	BootVolumeID    string
	BootVolumeLocal bool
	// DataVolumeIDs are the other attached block volumes (PersistentVolumes
	// from the CSI driver). They are detached before the server is
	// terminated and are NEVER deleted. Local data volumes cannot be
	// detached and go with the server.
	DataVolumeIDs []string
	// FlexibleIPIDs are the non-dynamic public IPs attached to the server.
	// Dynamic IPs are released with the server.
	FlexibleIPIDs []string
}

// ProviderID returns the Kubernetes providerID of the Instance.
func (s *Server) ProviderID() string {
	return fmt.Sprintf("scaleway://instance/%s/%s", s.Zone, s.ID)
}

// Tag returns the value of the first "<prefix><value>" tag, or "".
func (s *Server) Tag(prefix string) string {
	for _, t := range s.Tags {
		if v, ok := strings.CutPrefix(t, prefix); ok {
			return v
		}
	}
	return ""
}

// ParseProviderID splits a Scaleway providerID into zone and Instance ID.
// It accepts both scaleway://instance/<zone>/<id> and the
// scaleway://instances/<zone>/<id> spelling.
func ParseProviderID(providerID string) (scw.Zone, string, error) {
	rest, ok := strings.CutPrefix(providerID, "scaleway://")
	if !ok {
		return "", "", fmt.Errorf("providerID %q: missing scaleway:// prefix", providerID)
	}
	parts := strings.Split(rest, "/")
	if len(parts) != 3 || (parts[0] != "instance" && parts[0] != "instances") || parts[1] == "" || parts[2] == "" {
		return "", "", fmt.Errorf("providerID %q: want scaleway://instance/<zone>/<id>", providerID)
	}
	zone, err := scw.ParseZone(parts[1])
	if err != nil {
		return "", "", fmt.Errorf("providerID %q: %w", providerID, err)
	}
	return zone, parts[2], nil
}

// pendingCleanup is what is left to delete once a terminated server is
// gone: its root volume and flexible IPs.
type pendingCleanup struct {
	zone         scw.Zone
	bootVolumeID string
	bootLocal    bool
	ipIDs        []string
}

// ServerClient wraps the Instance and Block Storage APIs.
type ServerClient struct {
	instance *instance.API
	block    *block.API
	zones    []scw.Zone
	// pollInterval / goneTimeout are fields so tests can shrink them.
	pollInterval time.Duration
	goneTimeout  time.Duration

	// pending remembers, per server ID, the root volume and IPs still to
	// delete, so a retry after a timeout (server already gone, nothing left
	// to read them from) still deletes them. Lost on restart.
	mu      sync.Mutex
	pending map[string]pendingCleanup
}

// NewServerClient returns a ServerClient listing Instances in the zones of
// region.
func NewServerClient(scwClient *scw.Client, region scw.Region) *ServerClient {
	return &ServerClient{
		instance:     instance.NewAPI(scwClient),
		block:        block.NewAPI(scwClient),
		zones:        region.GetZones(),
		pollInterval: 5 * time.Second,
		goneTimeout:  3 * time.Minute,
		pending:      map[string]pendingCleanup{},
	}
}

// GetServer returns the Instance, or an error wrapping ErrServerNotFound.
func (c *ServerClient) GetServer(ctx context.Context, zone scw.Zone, id string) (*Server, error) {
	resp, err := c.instance.GetServer(&instance.GetServerRequest{Zone: zone, ServerID: id}, scw.WithContext(ctx))
	if err != nil {
		if isNotFound(err) {
			return nil, fmt.Errorf("server %s/%s: %w", zone, id, ErrServerNotFound)
		}
		return nil, fmt.Errorf("get server %s/%s: %w", zone, id, err)
	}
	return toServer(resp.Server), nil
}

// ListServers returns the Instances carrying all of tags, across the zones
// of the client's region.
func (c *ServerClient) ListServers(ctx context.Context, tags ...string) ([]*Server, error) {
	var out []*Server
	for _, zone := range c.zones {
		resp, err := c.instance.ListServers(&instance.ListServersRequest{Zone: zone, Tags: tags},
			scw.WithContext(ctx), scw.WithAllPages())
		if err != nil {
			return nil, fmt.Errorf("list servers in %s: %w", zone, err)
		}
		for _, s := range resp.Servers {
			out = append(out, toServer(s))
		}
	}
	return out, nil
}

func toServer(s *instance.Server) *Server {
	out := &Server{ID: s.ID, Zone: s.Zone, State: s.State, Tags: s.Tags}
	if s.CreationDate != nil {
		out.CreatedAt = *s.CreationDate
	}
	for _, v := range s.Volumes {
		if v == nil {
			continue
		}
		if v.Boot {
			out.BootVolumeID = v.ID
			out.BootVolumeLocal = v.VolumeType != instance.VolumeServerVolumeTypeSbsVolume &&
				v.VolumeType != instance.VolumeServerVolumeTypeBSSD
			continue
		}
		if v.VolumeType == instance.VolumeServerVolumeTypeSbsVolume || v.VolumeType == instance.VolumeServerVolumeTypeBSSD {
			out.DataVolumeIDs = append(out.DataVolumeIDs, v.ID)
		}
	}
	for _, ip := range s.PublicIPs {
		if ip != nil && !ip.Dynamic {
			out.FlexibleIPIDs = append(out.FlexibleIPIDs, ip.ID)
		}
	}
	return out
}

// TerminateServer deletes the Instance with its root volume and flexible
// IPs. Attached data volumes (PersistentVolumes) are detached first and are
// never deleted. It returns nil once the Instance, its root volume and its
// IPs are gone, including when the Instance was already gone.
//
// It blocks until the Instance has disappeared (bounded by goneTimeout).
// A server in a transient state (starting, stopping, locked) cannot be
// terminated yet: the error is retryable (see IsRetryable). Call it from a
// background context, never from a reconcile loop, and retry on error.
func (c *ServerClient) TerminateServer(ctx context.Context, zone scw.Zone, id string) error {
	srv, err := c.GetServer(ctx, zone, id)
	if errors.Is(err, ErrServerNotFound) {
		return c.finishPending(ctx, id)
	}
	if err != nil {
		return err
	}
	logger := log.FromContext(ctx).WithValues("server", id, "zone", zone)
	c.remember(id, pendingCleanup{zone: zone, bootVolumeID: srv.BootVolumeID, bootLocal: srv.BootVolumeLocal, ipIDs: srv.FlexibleIPIDs})

	switch srv.State {
	case instance.ServerStateRunning, instance.ServerStateStopped, instance.ServerStateStoppedInPlace:
	default:
		return fmt.Errorf("terminate server %s/%s: %w", zone, id,
			&scw.TransientStateError{Resource: "instance_server", ResourceID: id, CurrentState: string(srv.State)})
	}

	// Never let the server deletion take a PersistentVolume with it.
	for _, vid := range srv.DataVolumeIDs {
		_, err := c.instance.DetachServerVolume(&instance.DetachServerVolumeRequest{Zone: zone, ServerID: id, VolumeID: vid}, scw.WithContext(ctx))
		if err != nil && !isNotFound(err) {
			return fmt.Errorf("terminate server %s/%s: detach data volume %s first: %w", zone, id, vid, err)
		}
		logger.Info("detached data volume before terminating server", "volume", vid)
	}

	if srv.State == instance.ServerStateStopped {
		err = c.instance.DeleteServer(&instance.DeleteServerRequest{Zone: zone, ServerID: id}, scw.WithContext(ctx))
	} else {
		_, err = c.instance.ServerAction(&instance.ServerActionRequest{
			Zone: zone, ServerID: id, Action: instance.ServerActionTerminate,
		}, scw.WithContext(ctx))
	}
	if err != nil && !isNotFound(err) {
		return fmt.Errorf("terminate server %s/%s: %w", zone, id, err)
	}
	logger.Info("terminate requested", "state", srv.State, "bootVolume", srv.BootVolumeID, "flexibleIPs", srv.FlexibleIPIDs)

	if err := c.waitGone(ctx, zone, id); err != nil {
		return fmt.Errorf("terminate server %s/%s (root volume %q and IPs %v deleted on retry): %w",
			zone, id, srv.BootVolumeID, srv.FlexibleIPIDs, err)
	}
	return c.finishPending(ctx, id)
}

func (c *ServerClient) remember(id string, p pendingCleanup) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.pending[id] = p
}

// finishPending deletes the root volume and IPs of a server that is gone.
func (c *ServerClient) finishPending(ctx context.Context, id string) error {
	c.mu.Lock()
	p, ok := c.pending[id]
	c.mu.Unlock()
	if !ok {
		return nil
	}
	var errs []error
	if p.bootVolumeID != "" {
		if err := c.deleteVolume(ctx, p.zone, p.bootVolumeID, p.bootLocal); err != nil {
			errs = append(errs, err)
		}
	}
	for _, ipid := range p.ipIDs {
		err := c.instance.DeleteIP(&instance.DeleteIPRequest{Zone: p.zone, IP: ipid}, scw.WithContext(ctx))
		if err != nil && !isNotFound(err) {
			errs = append(errs, fmt.Errorf("delete ip %s/%s: %w", p.zone, ipid, err))
		}
	}
	if len(errs) > 0 {
		return errors.Join(errs...)
	}
	c.mu.Lock()
	delete(c.pending, id)
	c.mu.Unlock()
	return nil
}

func (c *ServerClient) waitGone(ctx context.Context, zone scw.Zone, id string) error {
	ctx, cancel := context.WithTimeout(ctx, c.goneTimeout)
	defer cancel()
	for {
		_, err := c.GetServer(ctx, zone, id)
		if errors.Is(err, ErrServerNotFound) {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("server still present: %w", ctx.Err())
		case <-time.After(c.pollInterval):
		}
	}
}

// deleteVolume deletes a root volume (Block API, or Instance API for a local
// one), waiting for it to be detached (the detach follows the server
// deletion asynchronously).
func (c *ServerClient) deleteVolume(ctx context.Context, zone scw.Zone, id string, local bool) error {
	ctx, cancel := context.WithTimeout(ctx, c.goneTimeout)
	defer cancel()
	for {
		var err error
		if local {
			err = c.instance.DeleteVolume(&instance.DeleteVolumeRequest{Zone: zone, VolumeID: id}, scw.WithContext(ctx))
		} else {
			err = c.block.DeleteVolume(&block.DeleteVolumeRequest{Zone: zone, VolumeID: id}, scw.WithContext(ctx))
		}
		if err == nil || isNotFound(err) {
			return nil
		}
		if !IsRetryable(err) && !isVolumeBusy(err) {
			return fmt.Errorf("delete volume %s/%s: %w", zone, id, err)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("delete volume %s/%s: %w (last error: %v)", zone, id, ctx.Err(), err)
		case <-time.After(c.pollInterval):
		}
	}
}

// isVolumeBusy matches the 409/412 the Block API returns while a volume is
// still attached or changing state.
func isVolumeBusy(err error) bool {
	var pf *scw.PreconditionFailedError
	if errors.As(err, &pf) {
		return true
	}
	var rerr *scw.ResponseError
	return errors.As(err, &rerr) && (rerr.StatusCode == 412 || rerr.StatusCode == 409)
}
