package pricing

import (
	"context"
	"time"

	"github.com/scaleway/scaleway-sdk-go/api/instance/v1"
	"github.com/scaleway/scaleway-sdk-go/scw"
	"golang.org/x/sync/errgroup"

	"github.com/no-inspi/karpenter-scaleway/pkg/scaleway"
)

// PricingUpdatePeriod is how often the background goroutine polls the
// Scaleway API. Mirrors karpenter-provider-azure's 12h cadence.
const PricingUpdatePeriod = 12 * time.Hour

// AvailabilityUpdatePeriod is how often stock availability alone is
// polled between price refreshes. Stock moves within minutes: with the
// 12h cadence a type in shortage at boot stayed masked for 12h, and a
// shortage that started after a refresh made Creates fail with
// creation_error until the circuit breaker opened.
const AvailabilityUpdatePeriod = 5 * time.Minute

// metricUpdateInterval is how often the staleness gauge is refreshed.
// Sub-minute so alerts based on lastUpdateAge react promptly when the
// 12h refresh starts to slip.
const metricUpdateInterval = 30 * time.Second

// Run starts the refresh loop and blocks until ctx is cancelled. Should
// be invoked after leader election so a single replica refreshes.
func (p *Provider) Run(ctx context.Context) {
	if err := p.refreshOnce(ctx); err != nil {
		p.log.Error(err, "initial pricing refresh failed; using baseline")
	}
	ticker := time.NewTicker(PricingUpdatePeriod)
	defer ticker.Stop()
	availTicker := time.NewTicker(AvailabilityUpdatePeriod)
	defer availTicker.Stop()
	metricTicker := time.NewTicker(metricUpdateInterval)
	defer metricTicker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-metricTicker.C:
			lastUpdateAge.Set(p.lastUpdateSeconds())
		case <-ticker.C:
			if err := p.refreshOnce(ctx); err != nil {
				p.log.Error(err, "pricing refresh failed; keeping previous prices")
			}
		case <-availTicker.C:
			if err := p.refreshAvailability(ctx); err != nil {
				p.log.Error(err, "availability refresh failed; keeping previous availability")
			}
		}
	}
}

// refreshOnce polls every zone in parallel, builds the new price and
// availability maps, and swaps both atomically. On any zone failure we
// conservatively abort the swap and keep previous state.
//
// Concurrency is capped at len(scaleway.AllZones) — one goroutine per zone
// — and ctx is propagated to each Scaleway call via scw.WithContext so a
// SIGTERM mid-refresh aborts in-flight HTTP requests instead of leaking.
//
// Both the catalog prices and GetServerTypesAvailability (stock)
// are issued from the same per-zone goroutine so a transient zone error
// fails the entire refresh — keeping prices and availability consistent
// rather than swapping a half-fresh state where the price says "$0.04"
// but Available is stale. Between two such refreshes,
// refreshAvailability updates the stock alone.
func (p *Provider) refreshOnce(ctx context.Context) error {
	zones := scaleway.AllZones
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(len(zones))
	priceMaps := make([]map[string]float64, len(zones))
	availMaps := make([]map[string]bool, len(zones))
	for i, zone := range zones {
		g.Go(func() error {
			pm, err := HourlyPrices(gctx, p.api, zone)
			if err != nil {
				return err
			}
			names := make([]string, 0, len(pm))
			for name := range pm {
				names = append(names, name)
			}
			am, err := p.zoneAvailability(gctx, zone, names)
			if err != nil {
				return err
			}
			priceMaps[i] = pm
			availMaps[i] = am
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		refreshTotal.WithLabelValues("fail").Inc()
		return err
	}
	nextPrices := make(map[scw.Zone]map[string]float64, len(zones))
	nextAvail := make(map[scw.Zone]map[string]bool, len(zones))
	missing := 0
	p.mu.RLock()
	for i, zone := range zones {
		// Start from the current prices so types the API did not price
		// keep their last known value, then overlay the live prices.
		merged := make(map[string]float64, len(p.prices[zone])+len(priceMaps[i]))
		for name, v := range p.prices[zone] {
			merged[name] = v
		}
		for name, v := range priceMaps[i] {
			merged[name] = v
		}
		for name := range p.prices[zone] {
			if _, ok := priceMaps[i][name]; !ok {
				missing++
			}
		}
		nextPrices[zone] = merged
		nextAvail[zone] = availMaps[i]
	}
	p.mu.RUnlock()
	if missing > 0 {
		p.log.Info("product catalog returned no hourly price for some known server types; keeping previous prices",
			"server_types", missing)
	}
	p.mu.Lock()
	p.prices = nextPrices
	p.available = nextAvail
	p.lastUpdate = time.Now()
	p.mu.Unlock()
	refreshTotal.WithLabelValues("success").Inc()
	lastUpdateAge.Set(0) // reset on success; Run() advances it between ticks.
	return nil
}

// zoneAvailability reads the stock of one zone. Every type in names starts
// available: a missing entry in the availability response means "no
// shortage signal", the same conservative read as the generator (see
// cmd/generate-catalog/main.go isAvailable). Only "shortage" masks a type;
// "scarce" still creates.
func (p *Provider) zoneAvailability(ctx context.Context, zone scw.Zone, names []string) (map[string]bool, error) {
	resp, err := p.api.GetServerTypesAvailability(
		&instance.GetServerTypesAvailabilityRequest{Zone: zone},
		scw.WithContext(ctx),
		scw.WithAllPages(),
	)
	if err != nil {
		return nil, err
	}
	am := make(map[string]bool, len(names))
	for _, name := range names {
		am[name] = true
	}
	for name, a := range resp.Servers {
		if a == nil {
			continue
		}
		if a.Availability == instance.ServerTypesAvailabilityShortage {
			am[name] = false
		}
	}
	return am, nil
}

// refreshAvailability polls the stock of every zone in parallel and swaps
// the availability maps, leaving prices and lastUpdate untouched. The
// types tracked per zone are the ones already known (catalog baseline or
// last price refresh). On any zone failure the previous availability is
// kept, as in refreshOnce.
func (p *Provider) refreshAvailability(ctx context.Context) error {
	zones := scaleway.AllZones
	p.mu.RLock()
	known := make([][]string, len(zones))
	for i, zone := range zones {
		for name := range p.available[zone] {
			known[i] = append(known[i], name)
		}
	}
	p.mu.RUnlock()

	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(len(zones))
	availMaps := make([]map[string]bool, len(zones))
	for i, zone := range zones {
		g.Go(func() error {
			am, err := p.zoneAvailability(gctx, zone, known[i])
			if err != nil {
				return err
			}
			availMaps[i] = am
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return err
	}
	next := make(map[scw.Zone]map[string]bool, len(zones))
	for i, zone := range zones {
		next[zone] = availMaps[i]
	}
	p.mu.Lock()
	p.available = next
	p.mu.Unlock()
	return nil
}
