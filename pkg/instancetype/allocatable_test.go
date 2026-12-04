package instancetype

import (
	"testing"

	"k8s.io/apimachinery/pkg/api/resource"
)

// Measured on Kapsule nodes (cluster on Kubernetes 1.35, 2026-12-04):
// nominal RAM of the server type, then the node's status.capacity and
// status.allocatable. The kubelet reserves 100m/512Mi (kube) +
// 100m/512Mi (system) + 100Mi (eviction) on every type; the VM itself
// exposes less memory than the nominal size.
var kapsuleMeasurements = []struct {
	name          string
	cpuMillicores int64
	nominalMi     int64
	capacityMi    int64
	allocatableMi int64
	allocCPUMilli int64
}{
	{"PRO2-XXS", 2000, 8 * 1024, 7424, 6300, 1800},
	{"PRO2-XS", 4000, 16 * 1024, 15475, 14351, 3800},
	{"PRO2-S", 8000, 32 * 1024, 31066, 29942, 7800},
	{"PRO2-M", 16000, 64 * 1024, 62247, 61123, 15800},
}

// allocatableSlackMi is how far below the measured allocatable the
// reported one may sit: enough to cover small differences between
// kernels, small enough not to waste a node's worth of memory.
const allocatableSlackMi = 128

// TestHydrate_AllocatableNeverExceedsKapsule guards the 2026-12-03 pprod
// loop: the provider reported 32284Mi allocatable for a PRO2-S whose
// kubelet allocates 29942Mi, so Karpenter kept launching PRO2-S nodes for
// a 30969Mi pod that kube-scheduler then refused.
func TestHydrate_AllocatableNeverExceedsKapsule(t *testing.T) {
	for _, m := range kapsuleMeasurements {
		t.Run(m.name, func(t *testing.T) {
			out := hydrate(&Catalog{Types: []TypeEntry{{
				Name:          m.name,
				Arch:          "amd64",
				CPUMillicores: m.cpuMillicores,
				MemoryBytes:   uint64(m.nominalMi) << 20,
				PodsPerNode:   110,
			}}})
			alloc := out[0].Allocatable()

			gotMi := alloc.Memory().Value() >> 20
			if gotMi > m.allocatableMi {
				t.Errorf("allocatable memory = %dMi, above the measured %dMi", gotMi, m.allocatableMi)
			}
			if gotMi < m.allocatableMi-allocatableSlackMi {
				t.Errorf("allocatable memory = %dMi, more than %dMi below the measured %dMi",
					gotMi, allocatableSlackMi, m.allocatableMi)
			}

			capMi := out[0].Capacity.Memory().Value() >> 20
			if capMi > m.capacityMi {
				t.Errorf("capacity memory = %dMi, above the measured %dMi", capMi, m.capacityMi)
			}

			wantCPU := resource.NewMilliQuantity(m.allocCPUMilli, resource.DecimalSI)
			if alloc.Cpu().Cmp(*wantCPU) != 0 {
				t.Errorf("allocatable cpu = %s, want %s", alloc.Cpu(), wantCPU)
			}
		})
	}
}
