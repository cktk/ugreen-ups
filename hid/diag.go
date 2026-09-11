//go:build windows

package hid

import (
	"fmt"
	"strings"
	"syscall"
	"unsafe"
)

// USB 设备类 GUID: {36FC9E60-C465-11CF-8056-444553540000}
// 描述符读取失败的"未知 USB 设备"也注册在这个类下（usb.inf / USB\DEVICE_DESCRIPTOR_FAILURE）。
var usbClassGUID = guid{0x36FC9E60, 0xC465, 0x11CF, [8]byte{0x80, 0x56, 0x44, 0x45, 0x53, 0x54, 0x00, 0x00}}

var (
	procSetupDiEnumDeviceInfo             = setupapi.NewProc("SetupDiEnumDeviceInfo")
	procSetupDiGetDeviceInstanceIDW       = setupapi.NewProc("SetupDiGetDeviceInstanceIdW")
	procSetupDiGetDeviceRegistryPropertyW = setupapi.NewProc("SetupDiGetDeviceRegistryPropertyW")
)

// SetupDiGetDeviceRegistryProperty 的 Property 取值
// （注意 SPDRP_HARDWAREID 是 0x01；0x03 是保留的 SPDRP_UNUSED0，
//
//	传进去只会得到 ERROR_INVALID_DATA，别踩这个坑）
const (
	spdrpDeviceDesc = 0x00000000
	spdrpHardwareID = 0x00000001
)

// 设备描述符请求失败时，Windows 会把它归到这条硬件 ID 下。
const hardwareIDDescriptorFailure = `USB\DEVICE_DESCRIPTOR_FAILURE`

// ProblemUSB 描述一个"在总线上、但没能正常起来"的 USB 设备。
type ProblemUSB struct {
	InstanceID string   // 设备实例 ID，如 USB\VID_0000&PID_0002\5&1e7e0b48&0&2
	Desc       string   // 设备描述
	HwIDs      []string // 硬件 ID 列表（REG_MULTI_SZ）
}

// DescriptorFailure 报告该设备是否卡在"设备描述符请求失败"。
//
// 这种状态下端口能检测到有东西插着，但设备对最基本的 GET_DESCRIPTOR 请求
// 完全不回应 —— 于是它连 USB 设备都算不上，也不会出现在 HID 枚举结果里。
// 常见的两种成因：设备固件卡死、数据线是"只充电"线或已损坏。
func (p ProblemUSB) DescriptorFailure() bool {
	for _, h := range p.HwIDs {
		if strings.EqualFold(strings.TrimSpace(h), hardwareIDDescriptorFailure) {
			return true
		}
	}
	return false
}

// ScanProblemUSB 列出当前在场、但处于"设备描述符请求失败"状态的 USB 设备。
//
// 只在找不到目标设备时调用，用于把"连不上"翻译成人能看懂的原因。
// 拿不到设备实例时返回空列表而不是错误 —— 诊断信息永远不该拖累主流程。
// ListUSBDevices 列出当前在场的全部 USB 类设备（诊断用）。
func ListUSBDevices() []ProblemUSB {
	out, _ := scanUSBDevices()
	return out
}

func ScanProblemUSB() []ProblemUSB {
	out, err := scanUSBDevices()
	if err != nil {
		return nil
	}
	problems := out[:0]
	for _, d := range out {
		if d.DescriptorFailure() {
			problems = append(problems, d)
		}
	}
	return problems
}

func scanUSBDevices() ([]ProblemUSB, error) {
	hdev, _, err := procSetupDiGetClassDevsW.Call(
		uintptr(unsafe.Pointer(&usbClassGUID)), 0, 0, uintptr(digcfPresent))
	if hdev == uintptr(^uintptr(0)) {
		return nil, fmt.Errorf("SetupDiGetClassDevsW: %v", err)
	}
	defer procSetupDiDestroyDeviceInfoList.Call(hdev)

	var devs []ProblemUSB
	for i := uint32(0); ; i++ {
		var info spDevInfoData
		info.cbSize = uint32(unsafe.Sizeof(info))
		ret, _, _ := procSetupDiEnumDeviceInfo.Call(hdev, uintptr(i), uintptr(unsafe.Pointer(&info)))
		if ret == 0 {
			break
		}
		d := ProblemUSB{
			InstanceID: deviceInstanceID(hdev, &info),
			Desc:       registryProperty(hdev, &info, spdrpDeviceDesc),
			HwIDs:      multiStringProperty(hdev, &info, spdrpHardwareID),
		}
		if d.InstanceID == "" {
			continue
		}
		devs = append(devs, d)
	}
	return devs, nil
}

// deviceInstanceID 取设备实例 ID（第一次调用问长度，第二次取内容）。
func deviceInstanceID(hdev uintptr, info *spDevInfoData) string {
	var required uint32
	procSetupDiGetDeviceInstanceIDW.Call(hdev, uintptr(unsafe.Pointer(info)),
		0, 0, uintptr(unsafe.Pointer(&required)))
	if required == 0 {
		return ""
	}
	buf := make([]uint16, required)
	if r, _, _ := procSetupDiGetDeviceInstanceIDW.Call(hdev, uintptr(unsafe.Pointer(info)),
		uintptr(unsafe.Pointer(&buf[0])), uintptr(required),
		uintptr(unsafe.Pointer(&required))); r == 0 {
		return ""
	}
	return utf16ToString(buf)
}

// registryProperty 读取字符串型注册表属性。
func registryProperty(hdev uintptr, info *spDevInfoData, prop uint32) string {
	var dataType, required uint32
	procSetupDiGetDeviceRegistryPropertyW.Call(hdev, uintptr(unsafe.Pointer(info)), uintptr(prop),
		0, 0, 0, uintptr(unsafe.Pointer(&required)))
	if required == 0 {
		return ""
	}
	buf := make([]uint16, required/2+1)
	if r, _, _ := procSetupDiGetDeviceRegistryPropertyW.Call(hdev, uintptr(unsafe.Pointer(info)),
		uintptr(prop), uintptr(unsafe.Pointer(&dataType)),
		uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)*2),
		uintptr(unsafe.Pointer(&required))); r == 0 {
		return ""
	}
	return utf16ToString(buf)
}

// multiStringProperty 读取 REG_MULTI_SZ 型注册表属性（硬件 ID / 兼容 ID）。
func multiStringProperty(hdev uintptr, info *spDevInfoData, prop uint32) []string {
	var dataType, required uint32
	procSetupDiGetDeviceRegistryPropertyW.Call(hdev, uintptr(unsafe.Pointer(info)), uintptr(prop),
		0, 0, 0, uintptr(unsafe.Pointer(&required)))
	if required == 0 {
		return nil
	}
	buf := make([]uint16, required/2+1)
	if r, _, _ := procSetupDiGetDeviceRegistryPropertyW.Call(hdev, uintptr(unsafe.Pointer(info)),
		uintptr(prop), uintptr(unsafe.Pointer(&dataType)),
		uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)*2),
		uintptr(unsafe.Pointer(&required))); r == 0 {
		return nil
	}
	// REG_MULTI_SZ：以 NUL 分隔、双 NUL 结尾
	var out []string
	start := 0
	for i, c := range buf {
		if c != 0 {
			continue
		}
		if i > start {
			out = append(out, syscall.UTF16ToString(buf[start:i]))
		} else if start > 0 {
			break // 连续两个 NUL，字符串列表结束
		}
		start = i + 1
	}
	return out
}
