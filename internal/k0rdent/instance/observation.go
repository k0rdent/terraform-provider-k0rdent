// Package instance contains host observations shared by the SDK and instance group reader.
package instance

import "github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"

type instanceFields k0rdent.Instance

// Observation is an instance with its hardware inventory converted to the
// 64-bit counts this package reports.
type Observation struct {
	instanceFields

	Inventory *Hardware `json:"inventory,omitempty"`
}

// FromWire copies the wire instance and converts any inventory. The generated
// Inventory field is cleared so callers read the converted one.
func FromWire(wire k0rdent.Instance) Observation {
	view := Observation{instanceFields: instanceFields(wire)}
	view.instanceFields.Inventory = nil
	if raw := wire.Inventory; raw != nil {
		view.Inventory = hardwareFromWire(raw)
	}
	return view
}

func hardwareFromWire(raw *k0rdent.HardwareSpecs) *Hardware {
	out := &Hardware{PCIDevicesLayout: raw.PciDevicesLayout}
	if cpu := raw.Cpu; cpu != nil {
		out.CPU = &CPU{Cores: k0rdent.WidenInt(cpu.Cores), FrequencyMHz: k0rdent.WidenInt(cpu.FrequencyMhz),
			Model: cpu.Model, Sockets: k0rdent.WidenInt(cpu.Sockets), Vendor: cpu.Vendor}
	}
	if gpu := raw.Gpu; gpu != nil {
		out.GPU = &GPU{Count: k0rdent.WidenInt(gpu.Count), Family: gpu.Family, Model: gpu.Model,
			Vendor: gpu.Vendor, VramGiB: k0rdent.WidenInt(gpu.VramGiB)}
	}
	if storage := raw.InternalStorage; storage != nil {
		out.InternalStorage = &Storage{BootDeviceSizeGiB: k0rdent.WidenInt(storage.BootDeviceSizeGiB),
			NVMeDeviceSizeGiB: k0rdent.WidenInt(storage.NvmeDeviceSizeGiB), NVMeDevices: k0rdent.WidenInt(storage.NvmeDevices)}
	}
	if nics := raw.Nics; nics != nil {
		out.NICs = &NICs{Ethernet: k0rdent.WidenInt(nics.Ethernet), Infiniband: k0rdent.WidenInt(nics.Infiniband)}
	}
	if mem := raw.Ram; mem != nil {
		out.RAM = &Memory{TotalGiB: k0rdent.WidenInt(mem.TotalGiB)}
	}
	return out
}

// HealthState returns the reported health state, or nil when the instance
// carries no health block.
func (o Observation) HealthState() *k0rdent.HealthState {
	if o.Health == nil {
		return nil
	}
	return o.Health.State
}

type pageFields k0rdent.InstancePage

// Page is one page of instance observations.
type Page struct {
	pageFields
	Instances []Observation `json:"instances"`
}

// Hardware preserves the sizes and counts in the server inventory.
type Hardware struct {
	CPU              *CPU                 `json:"cpu,omitempty"`
	GPU              *GPU                 `json:"gpu,omitempty"`
	InternalStorage  *Storage             `json:"internalStorage,omitempty"`
	NICs             *NICs                `json:"nics,omitempty"`
	PCIDevicesLayout *[]k0rdent.PciDevice `json:"pciDevicesLayout,omitempty"`
	RAM              *Memory              `json:"ram,omitempty"`
}

// CPU describes the processors the server inventory reported.
type CPU struct {
	Cores        *int64  `json:"cores,omitempty"`
	FrequencyMHz *int64  `json:"frequencyMhz,omitempty"`
	Model        *string `json:"model,omitempty"`
	Sockets      *int64  `json:"sockets,omitempty"`
	Vendor       *string `json:"vendor,omitempty"`
}

// GPU describes the accelerators the server inventory reported.
type GPU struct {
	Count   *int64  `json:"count,omitempty"`
	Family  *string `json:"family,omitempty"`
	Model   *string `json:"model,omitempty"`
	Vendor  *string `json:"vendor,omitempty"`
	VramGiB *int64  `json:"vramGiB,omitempty"`
}

// Storage describes the internal disks the server inventory reported.
type Storage struct {
	BootDeviceSizeGiB *int64 `json:"bootDeviceSizeGiB,omitempty"`
	NVMeDeviceSizeGiB *int64 `json:"nvmeDeviceSizeGiB,omitempty"`
	NVMeDevices       *int64 `json:"nvmeDevices,omitempty"`
}

// NICs counts the network interfaces the server inventory reported.
type NICs struct {
	Ethernet   *int64 `json:"ethernet,omitempty"`
	Infiniband *int64 `json:"infiniband,omitempty"`
}

// Memory describes the memory the server inventory reported.
type Memory struct {
	TotalGiB *int64 `json:"totalGiB,omitempty"`
}
