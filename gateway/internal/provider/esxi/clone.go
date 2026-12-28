package esxi

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/vmware/govmomi/find"
	"github.com/vmware/govmomi/object"
	"github.com/vmware/govmomi/view"
	"github.com/vmware/govmomi/vim25/mo"
	"github.com/vmware/govmomi/vim25/types"

	"vm-assistant/gateway/internal/provider"
)

type sourceVMHardware struct {
	guestID       string
	firmware      string
	datastoreName string
	srcDiskPath   string
	controller    types.BaseVirtualDevice
	adapterType   string
	networkName   string
	nicType       string
	defaultCPUs   int32
	defaultRAMMB  int64
}

// CloneVM الگوی Full Clone روی ESXi مستقل (MakeDirectory -> CopyVirtualDisk Thin -> CreateVM -> PowerOn) را اجرا می‌کند.
func (p *Provider) CloneVM(ctx context.Context, req provider.CloneRequest) (*provider.OpResult, error) {
	startedAt := time.Now()

	newName := strings.TrimSpace(req.Name)
	tplRef := strings.TrimSpace(req.Template)
	if newName == "" || tplRef == "" {
		return nil, provider.NewError(provider.ErrPolicyDenied, "template and name are required", false, nil)
	}
	if req.Resources.CPU != nil && *req.Resources.CPU <= 0 {
		return nil, provider.NewError(provider.ErrPolicyDenied, "cpu must be greater than 0", false, nil)
	}
	if req.Resources.RAMMB != nil && *req.Resources.RAMMB <= 0 {
		return nil, provider.NewError(provider.ErrPolicyDenied, "ram_mb must be greater than 0", false, nil)
	}

	client, err := p.ensureClient(ctx)
	if err != nil {
		return nil, err
	}

	finder := find.NewFinder(client.Client, true)
	dc, err := finder.DefaultDatacenter(ctx)
	if err != nil {
		return nil, mapError(err, "failed to load esxi datacenter")
	}
	finder.SetDatacenter(dc)

	// ۱. بررسی یکتایی نام و یافتن Golden VM / Template مبدا
	srcVM, err := p.findSourceTemplateAndCheckConflict(ctx, dc, tplRef, newName)
	if err != nil {
		return nil, err
	}

	if !p.isTemplate(srcVM.Summary.Config.Name, srcVM.Summary.Config.Template) {
		return nil, provider.NewError(provider.ErrInvalidState, fmt.Sprintf("source vm %q is not a template", tplRef), false, nil)
	}
	if mapPowerState(srcVM.Summary.Runtime.PowerState) != provider.PowerStopped {
		return nil, provider.NewError(provider.ErrInvalidState, "template VM must be stopped before cloning", false, nil)
	}

	// ۲. استخراج پویا از سخت‌افزار ماشین مبدا (دیسک، Datastore، کنترلر، GuestId، Firmware و شبکه)
	hw, err := inspectSourceVM(srcVM)
	if err != nil {
		return nil, err
	}

	ds, err := finder.Datastore(ctx, hw.datastoreName)
	if err != nil {
		return nil, mapError(err, fmt.Sprintf("datastore %q not found", hw.datastoreName))
	}
	folders, err := dc.Folders(ctx)
	if err != nil {
		return nil, mapError(err, "failed to load esxi folders")
	}
	pool, err := finder.DefaultResourcePool(ctx)
	if err != nil {
		return nil, mapError(err, "failed to load esxi default resource pool")
	}

	// ۳. ساخت پوشه جدید روی Datastore
	fm := object.NewFileManager(client.Client)
	dirPath := fmt.Sprintf("[%s] %s", hw.datastoreName, newName)
	if err := fm.MakeDirectory(ctx, dirPath, dc, true); err != nil {
		return nil, mapError(err, fmt.Sprintf("failed to create directory %q on datastore", dirPath))
	}

	cleanupDir := func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if task, delErr := fm.DeleteDatastoreFile(cleanupCtx, dirPath, dc); delErr == nil {
			_ = task.Wait(cleanupCtx)
		}
	}

	// ۴. کپی دیسک مبدا به‌صورت Thin در پوشهٔ ماشین جدید
	targetDiskPath := fmt.Sprintf("[%s] %s/%s.vmdk", hw.datastoreName, newName, newName)
	vdm := object.NewVirtualDiskManager(client.Client)
	diskSpec := &types.VirtualDiskSpec{
		DiskType:    string(types.VirtualDiskTypeThin),
		AdapterType: hw.adapterType,
	}

	copyTask, err := vdm.CopyVirtualDisk(ctx, hw.srcDiskPath, dc, targetDiskPath, dc, diskSpec, false)
	if err != nil {
		cleanupDir()
		return nil, mapError(err, "failed to start esxi disk copy")
	}
	copyRes, err := waitTask(ctx, copyTask, "copy_virtual_disk", startedAt)
	if err != nil {
		cleanupDir()
		return nil, err
	}
	if copyRes.State == provider.OpPending {
		return copyRes, nil
	}

	// ۵. تعریف سخت‌افزار ماشین جدید (کنترلر متناظر + دیسک کپی‌شده بدون ChildDisk + کارت شبکه)
	var devices object.VirtualDeviceList
	ctrl, err := createMatchingController(&devices, hw.controller)
	if err != nil {
		cleanupDir()
		return nil, provider.NewError(provider.ErrInternal, "failed to create disk controller", false, err)
	}
	devices = append(devices, ctrl)

	disk := devices.CreateDisk(ctrl, ds.Reference(), targetDiskPath)
	devices = append(devices, disk)

	var net object.NetworkReference
	if hw.networkName != "" {
		net, err = finder.Network(ctx, hw.networkName)
	}
	if net == nil || err != nil {
		net, err = finder.DefaultNetwork(ctx)
	}
	if err != nil {
		cleanupDir()
		return nil, mapError(err, "failed to locate esxi network")
	}
	backing, err := net.EthernetCardBackingInfo(ctx)
	if err != nil {
		cleanupDir()
		return nil, mapError(err, "failed to build network backing")
	}
	netdev, err := object.EthernetCardTypes().CreateEthernetCard(hw.nicType, backing)
	if err != nil {
		cleanupDir()
		return nil, provider.NewError(provider.ErrInternal, "failed to create ethernet card", false, err)
	}
	devices = append(devices, netdev)

	deviceChange, err := devices.ConfigSpec(types.VirtualDeviceConfigSpecOperationAdd)
	if err != nil {
		cleanupDir()
		return nil, provider.NewError(provider.ErrInternal, "failed to build device config spec", false, err)
	}

	// ۶. ساخت VM با اعمال مستقیم CPU و RAM سفارشی در VirtualMachineConfigSpec
	numCPUs := hw.defaultCPUs
	if req.Resources.CPU != nil {
		numCPUs = int32(*req.Resources.CPU)
	}
	memMB := hw.defaultRAMMB
	if req.Resources.RAMMB != nil {
		memMB = int64(*req.Resources.RAMMB)
	}

	vmSpec := types.VirtualMachineConfigSpec{
		Name:     newName,
		GuestId:  hw.guestID,
		Firmware: hw.firmware,
		NumCPUs:  numCPUs,
		MemoryMB: memMB,
		Files: &types.VirtualMachineFileInfo{
			VmPathName: fmt.Sprintf("[%s]", hw.datastoreName),
		},
		DeviceChange: deviceChange,
	}

	createTask, err := folders.VmFolder.CreateVM(ctx, vmSpec, pool, nil)
	if err != nil {
		cleanupDir()
		return nil, mapError(err, "failed to create esxi vm")
	}

	info, err := createTask.WaitForResult(ctx, nil)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return &provider.OpResult{
				TaskID:     createTask.Reference().Value,
				State:      provider.OpPending,
				DurationMS: time.Since(startedAt).Milliseconds(),
			}, nil
		}
		cleanupDir()
		return nil, mapError(err, "esxi create vm task failed")
	}

	newRef, ok := info.Result.(types.ManagedObjectReference)
	if !ok {
		return nil, provider.NewError(provider.ErrInternal, "esxi create vm returned unexpected result type", false, nil)
	}
	newVMID := fmt.Sprintf("esxi:%s", newRef.Value)

	// ۷. روشن کردن ماشین در صورت درخواست start=true
	if req.Start {
		newVMObj := object.NewVirtualMachine(client.Client, newRef)
		pwrTask, err := newVMObj.PowerOn(ctx)
		if err != nil {
			return nil, mapError(err, "esxi power on after clone failed")
		}
		pwrRes, err := waitTask(ctx, pwrTask, "start_cloned_vm", startedAt)
		if err != nil {
			return nil, err
		}
		pwrRes.VMID = newVMID
		return pwrRes, nil
	}

	return &provider.OpResult{
		VMID:       newVMID,
		TaskID:     createTask.Reference().Value,
		State:      provider.OpSucceeded,
		DurationMS: time.Since(startedAt).Milliseconds(),
	}, nil
}

func (p *Provider) findSourceTemplateAndCheckConflict(
	ctx context.Context,
	dc *object.Datacenter,
	tplRef, newName string,
) (*mo.VirtualMachine, error) {
	client, err := p.ensureClient(ctx)
	if err != nil {
		return nil, err
	}

	m := view.NewManager(client.Client)
	v, err := m.CreateContainerView(ctx, dc.Reference(), []string{"VirtualMachine"}, true)
	if err != nil {
		return nil, mapError(err, "failed to create esxi vm view")
	}
	defer func() { _ = v.Destroy(ctx) }()

	var rawVMs []mo.VirtualMachine
	if err := v.Retrieve(ctx, []string{"VirtualMachine"}, []string{"summary", "config"}, &rawVMs); err != nil {
		return nil, mapError(err, "failed to list esxi vms")
	}

	nativeTplID, _ := parseNativeID(tplRef)
	var matched *mo.VirtualMachine
	for i := range rawVMs {
		vm := &rawVMs[i]
		if strings.EqualFold(vm.Summary.Config.Name, newName) {
			return nil, provider.NewError(provider.ErrNameConflict, fmt.Sprintf("vm with name %q already exists", newName), false, nil)
		}
		if strings.EqualFold(vm.Summary.Config.Name, tplRef) || vm.Reference().Value == nativeTplID {
			matched = vm
		}
	}

	if matched == nil {
		return nil, provider.NewError(provider.ErrTemplateNotFound, fmt.Sprintf("template %q not found", tplRef), false, nil)
	}
	return matched, nil
}

func inspectSourceVM(srcVM *mo.VirtualMachine) (*sourceVMHardware, error) {
	if srcVM.Config == nil {
		return nil, provider.NewError(provider.ErrInternal, "source template config is unavailable", false, nil)
	}

	hw := &sourceVMHardware{
		guestID:      srcVM.Config.GuestId,
		firmware:     srcVM.Config.Firmware,
		adapterType:  string(types.VirtualDiskAdapterTypeLsiLogic),
		nicType:      "vmxnet3",
		defaultCPUs:  srcVM.Summary.Config.NumCpu,
		defaultRAMMB: int64(srcVM.Summary.Config.MemorySizeMB),
	}
	if hw.guestID == "" {
		hw.guestID = "otherLinux64Guest"
	}
	if hw.defaultCPUs <= 0 {
		hw.defaultCPUs = 1
	}
	if hw.defaultRAMMB <= 0 {
		hw.defaultRAMMB = 512
	}

	srcDevices := object.VirtualDeviceList(srcVM.Config.Hardware.Device)

	// یافتن اولین دیسک VMDK و کنترلر متصل به آن
	for _, dev := range srcDevices {
		disk, ok := dev.(*types.VirtualDisk)
		if !ok {
			continue
		}
		backing, ok := disk.Backing.(*types.VirtualDiskFlatVer2BackingInfo)
		if !ok || strings.TrimSpace(backing.FileName) == "" {
			continue
		}
		hw.srcDiskPath = backing.FileName
		hw.datastoreName = parseDatastoreName(backing.FileName)
		hw.controller = srcDevices.FindByKey(disk.ControllerKey)
		hw.adapterType = detectDiskAdapterType(hw.controller)
		break
	}

	if hw.srcDiskPath == "" || hw.datastoreName == "" {
		return nil, provider.NewError(provider.ErrInvalidState, "source template has no valid VMDK disk", false, nil)
	}

	// یافتن کارت شبکه و نام پورت‌گروپ متصل به آن
	for _, dev := range srcDevices {
		eth, ok := dev.(types.BaseVirtualEthernetCard)
		if !ok {
			continue
		}
		hw.nicType = detectNICType(dev)
		if netBacking, ok := eth.GetVirtualEthernetCard().Backing.(*types.VirtualEthernetCardNetworkBackingInfo); ok {
			hw.networkName = netBacking.DeviceName
		}
		break
	}

	return hw, nil
}

func parseDatastoreName(path string) string {
	start := strings.Index(path, "[")
	end := strings.Index(path, "]")
	if start >= 0 && end > start+1 {
		return strings.TrimSpace(path[start+1 : end])
	}
	return ""
}

func detectDiskAdapterType(ctrl types.BaseVirtualDevice) string {
	switch ctrl.(type) {
	case *types.VirtualIDEController:
		return string(types.VirtualDiskAdapterTypeIde)
	case *types.VirtualBusLogicController:
		return string(types.VirtualDiskAdapterTypeBusLogic)
	default:
		return string(types.VirtualDiskAdapterTypeLsiLogic)
	}
}

type virtualControllerDevice interface {
	types.BaseVirtualDevice
	types.BaseVirtualController
}

func createMatchingController(devices *object.VirtualDeviceList, srcCtrl types.BaseVirtualDevice) (virtualControllerDevice, error) {
	var (
		dev types.BaseVirtualDevice
		err error
	)
	switch srcCtrl.(type) {
	case *types.ParaVirtualSCSIController:
		dev, err = devices.CreateSCSIController("pvscsi")
	case *types.VirtualLsiLogicSASController:
		dev, err = devices.CreateSCSIController("lsilogic-sas")
	case *types.VirtualBusLogicController:
		dev, err = devices.CreateSCSIController("buslogic")
	case *types.VirtualIDEController:
		dev, err = devices.CreateIDEController()
	case *types.VirtualAHCIController:
		return &types.VirtualAHCIController{
			VirtualSATAController: types.VirtualSATAController{
				VirtualController: types.VirtualController{
					VirtualDevice: types.VirtualDevice{Key: -101},
					BusNumber:     0,
				},
			},
		}, nil
	default:
		dev, err = devices.CreateSCSIController("lsilogic")
	}
	if err != nil {
		return nil, err
	}
	ctrl, ok := dev.(virtualControllerDevice)
	if !ok {
		return nil, fmt.Errorf("controller %T does not implement BaseVirtualController", dev)
	}
	return ctrl, nil
}

func detectNICType(dev types.BaseVirtualDevice) string {
	switch dev.(type) {
	case *types.VirtualE1000e:
		return "e1000e"
	case *types.VirtualE1000:
		return "e1000"
	case *types.VirtualPCNet32:
		return "pcnet32"
	default:
		return "vmxnet3"
	}
}
