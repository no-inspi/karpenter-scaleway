package instancetype

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"sync"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	"sigs.k8s.io/karpenter/pkg/cloudprovider"
	"sigs.k8s.io/karpenter/pkg/scheduling"
)

//go:embed catalog.json
var catalogJSON []byte

var (
	loadOnce sync.Once
	loaded   *Catalog
	loadErr  error
)

// load parses the embedded catalog.json once. Panics on parse failure
// (an invalid embedded file is a programmer bug, not a runtime condition).
//
// The panic lives outside the sync.Once.Do closure so subsequent callers
// also fail loudly — sync.Once marks the call done on panic in the closure,
// which would leave `loaded` nil and produce nil-pointer dereferences in
// hydrate / filterCatalog instead of a clear diagnostic.
func load() *Catalog {
	loadOnce.Do(func() {
		loaded, loadErr = parseCatalog(catalogJSON)
	})
	if loadErr != nil {
		panic(fmt.Sprintf("instancetype: parse embedded catalog: %v", loadErr))
	}
	return loaded
}

func parseCatalog(data []byte) (*Catalog, error) {
	var c Catalog
	if err := json.Unmarshal(data, &c); err != nil {
		return nil, fmt.Errorf("unmarshal catalog: %w", err)
	}
	return &c, nil
}

// All returns every TypeEntry hydrated as a Karpenter cloudprovider.InstanceType
// with the embedded baseline price already in each Offering. Callers that
// need live pricing must run pricing.Provider.Hydrate on top.
func All() []*cloudprovider.InstanceType {
	return hydrate(load())
}

// Lookup returns the catalog entry for name hydrated as a fresh Karpenter
// InstanceType (safe to modify), or nil when the type is unknown.
func Lookup(name string) *cloudprovider.InstanceType {
	t := findFullEntry(load(), name)
	if t == nil {
		return nil
	}
	return hydrateOne(t)
}

// Node-level reservations applied to every instance type. Karpenter
// computes Allocatable = Capacity - Overhead and bin-packs against it, so
// an allocatable above the kubelet's makes Karpenter launch a node the pod
// cannot land on, then launch another one for the same pod.
//
// The values are the kubelet configuration of Kapsule pool nodes (read from
// /configz on a Kubernetes 1.35 cluster, identical on every type):
// kubeReserved 100m/512Mi, systemReserved 100m/512Mi, evictionHard
// memory.available<100Mi, so 200m CPU and 1124Mi memory in total. Kosmos
// cloud-init nodes reserve nothing, so the same values under-report their
// allocatable, which is the safe direction.
var (
	defaultKubeReserved = corev1.ResourceList{
		corev1.ResourceCPU:    resource.MustParse("100m"),
		corev1.ResourceMemory: resource.MustParse("512Mi"),
	}
	defaultSystemReserved = corev1.ResourceList{
		corev1.ResourceCPU:    resource.MustParse("100m"),
		corev1.ResourceMemory: resource.MustParse("512Mi"),
	}
	defaultEvictionThreshold = corev1.ResourceList{
		corev1.ResourceMemory: resource.MustParse("100Mi"),
	}
)

// The VM exposes less memory than the server type's nominal RAM (the
// firmware and the kernel keep their share before the kubelet sees it).
// Measured node capacity against nominal RAM on Kapsule:
//
//	PRO2-XXS  8Gi → 7424Mi  (-768Mi)
//	PRO2-XS  16Gi → 15475Mi (-909Mi)
//	PRO2-S   32Gi → 31066Mi (-1702Mi)
//	PRO2-M   64Gi → 62247Mi (-3289Mi, same on GP1-M)
//
// 5% of the nominal RAM plus 128Mi, never less than 768Mi, stays at or
// above every measured loss and at most 116Mi above it.
const (
	vmMemoryLossPercent = 5
	vmMemoryLossBase    = 128 << 20
	vmMemoryLossMin     = 768 << 20
)

// vmMemoryBytes returns the memory capacity the kubelet will report for a
// server type with the given nominal RAM.
func vmMemoryBytes(nominal uint64) int64 {
	loss := nominal*vmMemoryLossPercent/100 + vmMemoryLossBase
	if loss < vmMemoryLossMin {
		loss = vmMemoryLossMin
	}
	if loss >= nominal {
		return 0
	}
	return int64(nominal - loss)
}

func hydrate(c *Catalog) []*cloudprovider.InstanceType {
	out := make([]*cloudprovider.InstanceType, 0, len(c.Types))
	for _, t := range c.Types {
		offers := make(cloudprovider.Offerings, 0, len(t.Offerings))
		for _, o := range t.Offerings {
			offers = append(offers, &cloudprovider.Offering{
				Requirements: scheduling.NewRequirements(
					scheduling.NewRequirement(karpv1.CapacityTypeLabelKey, corev1.NodeSelectorOpIn, o.CapacityType),
					scheduling.NewRequirement(corev1.LabelTopologyZone, corev1.NodeSelectorOpIn, o.Zone),
				),
				Price:     o.PriceEURhr,
				Available: o.Available,
			})
		}
		out = append(out, &cloudprovider.InstanceType{
			Name: t.Name,
			Requirements: scheduling.NewRequirements(
				scheduling.NewRequirement(corev1.LabelInstanceTypeStable, corev1.NodeSelectorOpIn, t.Name),
				scheduling.NewRequirement(corev1.LabelArchStable, corev1.NodeSelectorOpIn, t.Arch),
				scheduling.NewRequirement(corev1.LabelOSStable, corev1.NodeSelectorOpIn, "linux"),
			),
			Capacity: corev1.ResourceList{
				corev1.ResourceCPU:    *resource.NewMilliQuantity(t.CPUMillicores, resource.DecimalSI),
				corev1.ResourceMemory: *resource.NewQuantity(vmMemoryBytes(t.MemoryBytes), resource.BinarySI),
				corev1.ResourcePods:   *resource.NewQuantity(t.PodsPerNode, resource.DecimalSI),
			},
			Overhead: &cloudprovider.InstanceTypeOverhead{
				KubeReserved:      defaultKubeReserved.DeepCopy(),
				SystemReserved:    defaultSystemReserved.DeepCopy(),
				EvictionThreshold: defaultEvictionThreshold.DeepCopy(),
			},
			Offerings: offers,
		})
	}
	return out
}
