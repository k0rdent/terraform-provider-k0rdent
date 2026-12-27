package provider

import (
	"github.com/hashicorp/terraform-plugin-framework/datasource/schema"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/instance"
)

const nameVendor = "vendor"

type instanceInventoryModel struct {
	CPU              *instanceCPUModel        `tfsdk:"cpu"`
	GPU              *instanceGPUModel        `tfsdk:"gpu"`
	InternalStorage  *instanceStorageModel    `tfsdk:"internal_storage"`
	NICs             *instanceNICsModel       `tfsdk:"nics"`
	PCIDevicesLayout []instancePCIDeviceModel `tfsdk:"pci_devices_layout"`
	RAM              *instanceRAMModel        `tfsdk:"ram"`
}

type instanceCPUModel struct {
	Cores        types.Int64  `tfsdk:"cores"`
	FrequencyMHz types.Int64  `tfsdk:"frequency_mhz"`
	Model        types.String `tfsdk:"model"`
	Sockets      types.Int64  `tfsdk:"sockets"`
	Vendor       types.String `tfsdk:"vendor"`
}

type instanceGPUModel struct {
	Count   types.Int64  `tfsdk:"count"`
	Family  types.String `tfsdk:"family"`
	Model   types.String `tfsdk:"model"`
	Vendor  types.String `tfsdk:"vendor"`
	VramGiB types.Int64  `tfsdk:"vram_gib"`
}

type instanceStorageModel struct {
	BootDeviceSizeGiB types.Int64 `tfsdk:"boot_device_size_gib"`
	NVMeDeviceSizeGiB types.Int64 `tfsdk:"nvme_device_size_gib"`
	NVMeDevices       types.Int64 `tfsdk:"nvme_devices"`
}

type instanceNICsModel struct {
	Ethernet   types.Int64 `tfsdk:"ethernet"`
	Infiniband types.Int64 `tfsdk:"infiniband"`
}

type instanceRAMModel struct {
	TotalGiB types.Int64 `tfsdk:"total_gib"`
}

type instancePCIDeviceModel struct {
	Description    types.String `tfsdk:"description"`
	Device         types.String `tfsdk:"device"`
	DeviceCategory types.String `tfsdk:"device_category"`
	GUID           types.String `tfsdk:"guid"`
	IsDPU          types.Bool   `tfsdk:"is_dpu"`
	IsPrimaryDPU   types.Bool   `tfsdk:"is_primary_dpu"`
	MACAddress     types.String `tfsdk:"mac_address"`
	NUMANode       types.Int64  `tfsdk:"numa_node"`
	Path           types.String `tfsdk:"path"`
	Slot           types.String `tfsdk:"slot"`
	Vendor         types.String `tfsdk:"vendor"`
}

func instanceInventoryAttribute() schema.SingleNestedAttribute {
	return computedObject("Hardware reported by the host's latest inventory snapshot. Null when omitted by the API. An empty snapshot has all fields null. Individual fields are null when omitted.",
		map[string]schema.Attribute{
			"cpu": computedObject("Processor inventory, including socket and core counts.", map[string]schema.Attribute{
				"cores":         computedInt64("Total physical cores across all sockets."),
				"frequency_mhz": computedInt64("Base clock frequency in MHz."),
				"model":         computedString("CPU model name reported by the host."),
				"sockets":       computedInt64("Populated CPU sockets."),
				nameVendor:      computedString("CPU vendor string reported by the host."),
			}),
			"gpu": computedObject("Installed GPUs, when reported.", map[string]schema.Attribute{
				nameCount:  computedInt64("Number of GPUs."),
				"family":   computedString("GPU family or architecture."),
				"model":    computedString("GPU model name reported by the host."),
				nameVendor: computedString("GPU vendor string reported by the host."),
				"vram_gib": computedInt64("Memory per GPU in GiB."),
			}),
			"internal_storage": computedObject("Storage installed in the host.", map[string]schema.Attribute{
				"boot_device_size_gib": computedInt64("Boot device capacity in GiB."),
				"nvme_device_size_gib": computedInt64("Capacity per NVMe device in GiB."),
				"nvme_devices":         computedInt64("Number of NVMe devices."),
			}),
			"nics": computedObject("Data-plane network interface counts.", map[string]schema.Attribute{
				"ethernet":           computedInt64("Number of Ethernet interfaces."),
				nameInfiniBandFabric: computedInt64("Number of InfiniBand interfaces."),
			}),
			"pci_devices_layout": computedObjectList("Per-slot network device layout. Null when omitted, empty when the API reports an empty list.", map[string]schema.Attribute{
				"description":     computedString("Device description reported for this PCI slot."),
				"device":          computedString("Device identifier reported for this PCI slot."),
				"device_category": computedString("Device class, such as Ethernet or InfiniBand."),
				"guid":            computedString("Reported InfiniBand GUID."),
				"is_dpu":          computedBool("Whether the inventory identifies this as a DPU port."),
				"is_primary_dpu":  computedBool("Whether the inventory identifies this as the primary DPU port."),
				"mac_address":     computedString("Reported Ethernet MAC address."),
				"numa_node":       computedInt64("NUMA node number."),
				"path":            computedString("Kernel device path."),
				"slot":            computedString("PCI slot in domain:bus:device.function form."),
				nameVendor:        computedString("Device vendor reported for this PCI slot."),
			}),
			"ram": computedObject("Host memory inventory, including installed capacity.", map[string]schema.Attribute{
				"total_gib": computedInt64("Total installed memory in GiB."),
			}),
		})
}

func instanceInventoryOf(in *instance.Hardware) *instanceInventoryModel {
	if in == nil {
		return nil
	}
	out := &instanceInventoryModel{}
	if cpu := in.CPU; cpu != nil {
		out.CPU = &instanceCPUModel{
			Cores: int64OrNull(cpu.Cores), FrequencyMHz: int64OrNull(cpu.FrequencyMHz),
			Model: stringOrNull(cpu.Model), Sockets: int64OrNull(cpu.Sockets), Vendor: stringOrNull(cpu.Vendor),
		}
	}
	if gpu := in.GPU; gpu != nil {
		out.GPU = &instanceGPUModel{
			Count: int64OrNull(gpu.Count), Family: stringOrNull(gpu.Family), Model: stringOrNull(gpu.Model),
			Vendor: stringOrNull(gpu.Vendor), VramGiB: int64OrNull(gpu.VramGiB),
		}
	}
	if storage := in.InternalStorage; storage != nil {
		out.InternalStorage = &instanceStorageModel{
			BootDeviceSizeGiB: int64OrNull(storage.BootDeviceSizeGiB), NVMeDeviceSizeGiB: int64OrNull(storage.NVMeDeviceSizeGiB),
			NVMeDevices: int64OrNull(storage.NVMeDevices),
		}
	}
	if nics := in.NICs; nics != nil {
		out.NICs = &instanceNICsModel{Ethernet: int64OrNull(nics.Ethernet), Infiniband: int64OrNull(nics.Infiniband)}
	}
	if layout := in.PCIDevicesLayout; layout != nil {
		out.PCIDevicesLayout = make([]instancePCIDeviceModel, 0, len(*layout))
		for _, device := range *layout {
			out.PCIDevicesLayout = append(out.PCIDevicesLayout, instancePCIDeviceModel{
				Description: stringOrNull(device.Description), Device: stringOrNull(device.Device),
				DeviceCategory: types.StringValue(string(device.DeviceCategory)), GUID: stringOrNull(device.Guid),
				IsDPU: boolOrNull(device.IsDpu), IsPrimaryDPU: boolOrNull(device.IsPrimaryDpu),
				MACAddress: stringOrNull(device.MacAddress), NUMANode: int64OrNull(device.NumaNode),
				Path: stringOrNull(device.Path), Slot: types.StringValue(device.Slot), Vendor: stringOrNull(device.Vendor),
			})
		}
	}
	if ram := in.RAM; ram != nil {
		out.RAM = &instanceRAMModel{TotalGiB: int64OrNull(ram.TotalGiB)}
	}
	return out
}
