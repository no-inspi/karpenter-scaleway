package pricing

import (
	"context"
	"errors"
	"testing"

	"github.com/scaleway/scaleway-sdk-go/api/instance/v1"
	"github.com/scaleway/scaleway-sdk-go/scw"
	"sigs.k8s.io/karpenter/pkg/cloudprovider"
)

func availableAfter(t *testing.T, p *Provider, name string) bool {
	t.Helper()
	out := p.Hydrate([]*cloudprovider.InstanceType{mkType(name, "fr-par-1")})
	return out[0].Offerings[0].Available
}

func stockAPI(a instance.ServerTypesAvailability) *FakeAPI {
	return &FakeAPI{
		Data: map[scw.Zone]map[string]*instance.ServerType{
			scw.ZoneFrPar1: {"PRO2-M": {HourlyPrice: 0.40}},
		},
		Avail: map[scw.Zone]map[string]instance.ServerTypesAvailability{
			scw.ZoneFrPar1: {"PRO2-M": a},
		},
	}
}

// A shortage that starts after the 12h price refresh must reach Karpenter
// on the next availability refresh: on 2026-12-04 PRO2-M ran out in
// fr-par-1 after the morning refresh, two Creates failed with
// creation_error and the circuit breaker opened.
func TestProvider_RefreshAvailabilityMasksNewShortage(t *testing.T) {
	api := stockAPI(instance.ServerTypesAvailabilityScarce)
	p := NewProvider(api, nil)
	if err := p.refreshOnce(context.Background()); err != nil {
		t.Fatalf("refresh: %v", err)
	}
	if !availableAfter(t, p, "PRO2-M") {
		t.Fatal("scarce PRO2-M should be available")
	}

	api.Avail[scw.ZoneFrPar1]["PRO2-M"] = instance.ServerTypesAvailabilityShortage
	if err := p.refreshAvailability(context.Background()); err != nil {
		t.Fatalf("refresh availability: %v", err)
	}
	if availableAfter(t, p, "PRO2-M") {
		t.Fatal("PRO2-M is in shortage; Available must be false")
	}
	if got, _ := p.Price(scw.ZoneFrPar1, "PRO2-M"); got != 0.40 {
		t.Fatalf("availability refresh changed the price: %v", got)
	}
}

// The reverse case is the 2026-12-03 one: a type in shortage when the
// controller started stayed masked for 12h after the stock came back.
func TestProvider_RefreshAvailabilityUnmasksRestock(t *testing.T) {
	api := stockAPI(instance.ServerTypesAvailabilityShortage)
	p := NewProvider(api, nil)
	if err := p.refreshOnce(context.Background()); err != nil {
		t.Fatalf("refresh: %v", err)
	}
	if availableAfter(t, p, "PRO2-M") {
		t.Fatal("PRO2-M in shortage should be unavailable")
	}

	api.Avail[scw.ZoneFrPar1]["PRO2-M"] = instance.ServerTypesAvailabilityScarce
	if err := p.refreshAvailability(context.Background()); err != nil {
		t.Fatalf("refresh availability: %v", err)
	}
	if !availableAfter(t, p, "PRO2-M") {
		t.Fatal("PRO2-M is back in stock; Available must be true")
	}
}

func TestProvider_RefreshAvailabilityFailureKeepsPreviousState(t *testing.T) {
	api := stockAPI(instance.ServerTypesAvailabilityShortage)
	p := NewProvider(api, nil)
	if err := p.refreshOnce(context.Background()); err != nil {
		t.Fatalf("refresh: %v", err)
	}

	api.Avail[scw.ZoneFrPar1]["PRO2-M"] = instance.ServerTypesAvailabilityAvailable
	api.ErrFor = map[scw.Zone]error{scw.ZoneFrPar2: errors.New("boom")}
	if err := p.refreshAvailability(context.Background()); err == nil {
		t.Fatal("want an error when a zone fails")
	}
	if availableAfter(t, p, "PRO2-M") {
		t.Fatal("a failed refresh must keep the previous availability")
	}
}
