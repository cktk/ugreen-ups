//go:build windows

// ups-monitor — 绿联 UGREEN US3000 UPS 实时监控工具。
//
// 通过 USB HID 直接读取设备遥测帧，无需安装任何驱动或第三方软件。
// 支持三种用法：终端实时面板（默认）、单次/JSON 输出、Web 仪表盘。
package main

import (
	"bufio"
	"encoding/csv"
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode/utf8"
	"unsafe"

	hid "ugreen-ups/hid"
	"ugreen-ups/protocol"
)

// ---------------------------------------------------------------- 控制台（Windows）

var (
	k32                    = syscall.NewLazyDLL("kernel32.dll")
	procSetConsoleOutputCP = k32.NewProc("SetConsoleOutputCP")
	procGetConsoleMode     = k32.NewProc("GetConsoleMode")
	procSetConsoleMode     = k32.NewProc("SetConsoleMode")
	procGetStdHandle       = k32.NewProc("GetStdHandle")
	procAttachConsole      = k32.NewProc("AttachConsole")
)

// runStart 记录进程启动时刻，用于面板上显示「已运行 xxx」——
// 长期运行时，一个孤零零的帧数说明不了什么，配合运行时长才有意义。
var runStart = time.Now()

const (
	stdOutputHandle                 = ^uintptr(10) // STD_OUTPUT_HANDLE == -11
	stdErrorHandle                  = ^uintptr(11) // STD_ERROR_HANDLE  == -12
	invalidHandleValue              = ^uintptr(0)  // INVALID_HANDLE_VALUE == -1
	enableVirtualTerminalProcessing = 0x0004
	cpUTF8                          = 65001
	attachParentProcess             = ^uintptr(0) // ATTACH_PARENT_PROCESS == -1
)

// attachParentConsole 让 GUI 子系统程序把标准输出接回启动它的控制台，
// 使 -once / -json / -console 在 cmd 中运行时可正常打印。
//
// 关键：仅当标准句柄本身无效（GUI 程序从 cmd 启动时的默认状态）才重定向到 CONOUT$，
// 以免破坏 `>` 文件重定向与管道（此时句柄有效，必须保持原样）。
func attachParentConsole() {
	if r, _, _ := procAttachConsole.Call(attachParentProcess); r == 0 {
		return // 无父控制台（如双击运行），保持原样
	}
	if h, _, _ := procGetStdHandle.Call(stdOutputHandle); h == 0 || h == invalidHandleValue {
		if out, err := os.OpenFile("CONOUT$", os.O_WRONLY, 0); err == nil {
			os.Stdout = out
		}
	}
	if h, _, _ := procGetStdHandle.Call(stdErrorHandle); h == 0 || h == invalidHandleValue {
		if out, err := os.OpenFile("CONOUT$", os.O_WRONLY, 0); err == nil {
			os.Stderr = out
		}
	}
}

// initConsole 启用 UTF-8 输出与 ANSI 转义序列支持。
func initConsole() {
	procSetConsoleOutputCP.Call(uintptr(cpUTF8))
	h, _, _ := procGetStdHandle.Call(uintptr(stdOutputHandle))
	if h == 0 {
		return
	}
	var mode uint32
	if ret, _, _ := procGetConsoleMode.Call(h, uintptr(unsafe.Pointer(&mode))); ret != 0 {
		procSetConsoleMode.Call(h, uintptr(mode|enableVirtualTerminalProcessing))
	}
}

// ---------------------------------------------------------------- ANSI 配色

const (
	cReset  = "\033[0m"
	cBold   = "\033[1m"
	cDim    = "\033[2m"
	cGreen  = "\033[32m"
	cYellow = "\033[33m"
	cRed    = "\033[31m"
	cCyan   = "\033[36m"
	cBlue   = "\033[34m"
	cWhite  = "\033[97m"
)

// ---------------------------------------------------------------- 主程序

var (
	fOnce     = flag.Bool("once", false, "仅读取一帧后退出")
	fJSON     = flag.Bool("json", false, "以 JSON 格式输出")
	fWeb      = flag.String("web", "", "启动 Web 仪表盘，例如 -web :8080")
	fList     = flag.Bool("list", false, "列出系统中所有 HID 设备")
	fCSV      = flag.String("csv", "", "同时将数据追加写入 CSV 文件")
	fRaw      = flag.Bool("raw", false, "额外显示原始帧十六进制")
	fInterval = flag.Int("i", 1000, "采样间隔（毫秒）")
	fQuiet    = flag.Bool("q", false, "静默模式，不打印表头")

	fNoBrowser = flag.Bool("no-browser", false, "Web 模式下不自动打开浏览器")
	fTray      = flag.Bool("tray", true, "true=GUI 窗口+系统托盘（默认）；false=仅后台 Web 服务")
	fConsole   = flag.Bool("console", false, "以终端实时面板运行（需从控制台窗口启动）")

	// 低电量自动保护
	fLow    = flag.Int("low", 0, "电量低于此百分比时触发电源动作（0=关闭，范围 1-100）")
	fAction = flag.String("action", "shutdown", "低电量动作: shutdown(关机)/sleep(睡眠)/hibernate(休眠)")
)

// gLowBattery 低电量保护状态机，由 main() 依据命令行参数或配置文件初始化。
var gLowBattery *lowBatteryGuard

// consolePaused 在终端配置菜单期间为 1，暂停面板刷新与保护评估。
var consolePaused int32

// gTrayMode 标记当前是否以托盘模式运行（影响退出键行为）。
var gTrayMode bool

func main() {
	logInit()
	defer func() {
		if r := recover(); r != nil {
			logf("PANIC in main: %v\n%s", r, debug.Stack())
			msgBox("UGREEN UPS Monitor 崩溃", fmt.Sprintf("%v", r))
			os.Exit(1)
		}
	}()
	logf("=== 启动 %v ===", os.Args)

	flag.Usage = func() {
		fmt.Fprintf(os.Stderr,
			"UGREEN US3000 UPS 监控工具\n\n用法:\n  %s [选项]\n\n选项:\n", os.Args[0])
		flag.PrintDefaults()
		fmt.Fprintf(os.Stderr, "\n示例:\n"+
			"  %s                 终端实时面板\n"+
			"  %s -once -json     读取一次并以 JSON 输出\n"+
			"  %s -web :8080      启动 Web 仪表盘\n"+
			"  %s -csv ups.csv    实时面板并记录 CSV\n"+
			"  %s -low 20 -action shutdown  电量低于 20%% 时自动关机\n", os.Args[0], os.Args[0], os.Args[0], os.Args[0], os.Args[0])
	}
	flag.Parse()

	if *fLow < 0 || *fLow > 100 {
		fmt.Fprintf(os.Stderr, "错误: -low 必须介于 0–100 之间\n")
		os.Exit(2)
	}

	// 低电量保护配置：启动参数优先；否则读取已保存的配置文件（ups-monitor.json）。
	set := map[string]bool{}
	flag.Visit(func(f *flag.Flag) { set[f.Name] = true })
	low, action := *fLow, *fAction
	var autostart bool
	if set["low"] || set["action"] {
		switch action {
		case "shutdown", "sleep", "hibernate", "none":
		default:
			fmt.Fprintf(os.Stderr, "错误: -action 必须是 shutdown / sleep / hibernate / none 之一\n")
			os.Exit(2)
		}
		gLowBattery = newLowBatteryGuard(low, action)
		if ec, ok := loadConfig(); ok {
			autostart = ec.Autostart // 保留已配置的开机自启
		}
		if err := saveConfig(AppConfig{Low: low, Action: action, Autostart: autostart}); err != nil {
			fmt.Fprintf(os.Stderr, "警告: 保存配置失败: %v\n", err)
		}
	} else if cfg, ok := loadConfig(); ok {
		gLowBattery = newLowBatteryGuard(cfg.Low, cfg.Action)
		autostart = cfg.Autostart
	} else {
		gLowBattery = newLowBatteryGuard(low, action)
	}
	gAutostart.Store(autostart)
	// 开机自启：将配置同步到注册表 Run 键（断电恢复后自动重新运行监控）
	if err := setAutostart(gAutostart.Load()); err != nil {
		fmt.Fprintf(os.Stderr, "警告: 设置开机自启失败: %v\n", err)
	}

	initConsole()

	if *fList {
		runListGUI()
		return
	}
	if *fConsole {
		// 终端实时面板（需从 cmd 等控制台启动）
		attachParentConsole()
		initConsole()
		runConsole(false)
		return
	}
	if !*fTray {
		// 无 GUI/托盘：仅运行 Web 监控服务（适合服务器或无界面环境）。
		// 端口缺省为 127.0.0.1:0（仅本机、系统随机分配），避免固定占用 8080。
		addr := *fWeb
		if addr == "" {
			addr = "127.0.0.1:0"
		}
		runWeb(addr, *fNoBrowser)
		return
	}
	if *fOnce {
		// 单次 JSON/文本输出，接回父控制台以便在 cmd 中查看
		attachParentConsole()
		initConsole()
		runOnce()
		return
	}
	runGUI()
}

// openUPS 连接 UPS 的私有遥测接口。
func openUPS() (*hid.Device, error) {
	return hid.OpenVendor()
}

// usbProbeHint 在找不到 UPS 时，把"为什么连不上"翻译成人能执行的原因。
// 返回空字符串表示总线上没发现异常设备，交给调用方给通用提示。
//
// 最值得解释的一种情况是"设备描述符请求失败"：端口明确看到有东西插着，
// 但设备连最基本的 GET_DESCRIPTOR 都不应答，于是它连 USB 设备都算不上，
// 自然也不会出现在 HID 枚举结果里。此时界面若只说"未连接"，用户只会
// 反复插拔同样一根线；必须告诉他换成"给设备本体断电重启"。
func usbProbeHint() string {
	for _, p := range hid.ScanProblemUSB() {
		if !p.DescriptorFailure() {
			continue
		}
		return fmt.Sprintf(
			"USB 端口上检测到设备（%s），但它不响应设备描述符请求（USB\\DEVICE_DESCRIPTOR_FAILURE）。\n"+
				"  端口能看到有东西插着，设备却连最基本的 USB 握手都不应答，所以系统没把它识别成 USB 设备，\n"+
				"  程序也就无从打开它。常见成因：① 设备固件卡死；② 数据线是只充电线或已损坏。\n"+
				"  处理办法：拔掉 USB 线，给 UPS 本体断电重启（拔掉电源适配器、关闭输出开关，等待约 1 分钟）\n"+
				"  后再插回；换一根确定能传数据的 USB 线、换一个 USB 口也值得一试。",
			p.InstanceID)
	}
	return ""
}

// usbHintCached 缓存 usbProbeHint 的结果：断连时每秒都会问一次，
// 而扫一遍 USB 类设备要遍历设备树，没必要按刷新频率反复做。
func usbHintCached() string {
	usbHintMu.Lock()
	defer usbHintMu.Unlock()
	if time.Since(usbHintAt) < usbHintTTL {
		return usbHintVal
	}
	usbHintVal = usbProbeHint()
	usbHintAt = time.Now()
	return usbHintVal
}

var (
	usbHintMu  sync.Mutex
	usbHintVal string
	usbHintAt  time.Time
	usbHintTTL = 5 * time.Second
)

// connFailHint 拼出"连不上"时的完整提示：通用建议 + 总线上的具体异常（若有）。
func connFailHint() string {
	hint := "请检查 UPS 的 USB 数据线是否已连接（换一个 USB 口或换一根数据线也可以试试）。"
	if specific := usbHintCached(); specific != "" {
		hint = specific
	}
	return hint
}

func listDevices() {
	infos, err := hid.List()
	if err != nil {
		fmt.Fprintf(os.Stderr, "枚举失败: %v\n", err)
		os.Exit(1)
	}
	fmt.Printf("系统 HID 设备 (%d 个):\n\n", len(infos))
	fmt.Printf("  %-6s %-6s %-8s %-8s %-6s %s\n", "VID", "PID", "UsagePage", "Usage", "输入", "路径")
	for _, i := range infos {
		mark := "  "
		if i.VendorID == hid.UgreenVID {
			mark = "* "
		}
		fmt.Printf("%s%04X   %04X   0x%04X     0x%04X    %-6d %s\n",
			mark, i.VendorID, i.ProductID, i.UsagePage, i.Usage, i.InputLen, i.Path)
	}
	fmt.Println("\n(* = 绿联 UPS 相关接口)")
}

func runOnce() {
	dev, err := openUPS()
	if err != nil {
		fmt.Fprintf(os.Stderr, "%s连接 UPS 失败: %v%s\n", cRed, err, cReset)
		fmt.Fprintln(os.Stderr, connFailHint())
		os.Exit(1)
	}
	defer dev.Close()

	raw, err := dev.Read(5000)
	if err != nil {
		fmt.Fprintf(os.Stderr, "%s读取失败: %v%s\n", cRed, err, cReset)
		os.Exit(1)
	}
	s, err := protocol.Parse(raw)
	if err != nil {
		fmt.Fprintf(os.Stderr, "%s解析失败: %v%s\n", cRed, err, cReset)
		os.Exit(1)
	}
	// 补充设备信息
	if f, err := dev.GetFeature(0x06, 0); err == nil && len(f) >= 6 {
		soc := int(f[1])
		if soc > 0 && soc <= 100 {
			s.ChargePercent = soc // BMS 上报值优先
		}
	}
	printJSON(dev, s)
}

type jsonOut struct {
	Device deviceInfo `json:"device"`
	Sample sampleJSON `json:"sample"`
}

type deviceInfo struct {
	Manufacturer string `json:"manufacturer"`
	Product      string `json:"product"`
	Serial       string `json:"serial"`
	VendorID     string `json:"vendor_id"`
	ProductID    string `json:"product_id"`
	// USBVersion 是 USB 设备描述符里的 bcdDevice（HIDD_ATTRIBUTES.VersionNumber），
	// 例如 "1.00"。它表示 USB 接口版本，**不是固件版本**，早期版本把它当成固件显示是错的。
	USBVersion string `json:"usb_version"`
	// 以下三项来自私有遥测帧头，读到第一帧后才有值（见 applyVersion）。
	Firmware string `json:"firmware"`
	Hardware string `json:"hardware"`
	Protocol string `json:"protocol"`
}

// deviceInfoFrom 由已打开的 HID 句柄生成设备信息。
// 版本号中只有 USB 接口版本此时可知；固件/硬件/协议版本要等读到第一帧再补。
func deviceInfoFrom(dev *hid.Device) deviceInfo {
	if dev == nil {
		return deviceInfo{
			Manufacturer: "UGREEN", Product: "US3000",
			Serial: "—", VendorID: "2B89", ProductID: "FFFF",
			USBVersion: "—", Firmware: "—", Hardware: "—", Protocol: "—",
		}
	}
	return deviceInfo{
		Manufacturer: dev.Manufacturer,
		Product:      dev.Product,
		Serial:       dev.Serial,
		VendorID:     fmt.Sprintf("%04X", dev.VendorID),
		ProductID:    fmt.Sprintf("%04X", dev.ProductID),
		USBVersion:   fmt.Sprintf("%d.%02d", dev.Version>>8, dev.Version&0xFF),
		Firmware:     "—", Hardware: "—", Protocol: "—",
	}
}

// applyVersion 用遥测帧头里的版本号补齐固件/硬件/协议版本。
func (di *deviceInfo) applyVersion(v protocol.Version) {
	if !v.Known {
		return
	}
	di.Firmware = v.Firmware()
	di.Hardware = fmt.Sprintf("V%d", v.HWVersion)
	di.Protocol = v.Protocol()
}

type sampleJSON struct {
	Time           string  `json:"time"`
	Status         string  `json:"status"`
	StatusCode     string  `json:"status_code"`
	Online         bool    `json:"online"`
	Charging       bool    `json:"charging"`
	InputVoltage   float64 `json:"input_voltage_v"`
	OutputVoltage  float64 `json:"output_voltage_v"`
	InputCurrent   float64 `json:"input_current_a"`
	InputPower     float64 `json:"input_power_w"`
	BatteryVoltage float64 `json:"battery_voltage_v"`
	ChargePercent  int     `json:"battery_charge_percent"`
	ChargeCurrent  float64 `json:"charge_current_ma"`
	LoadPercent    int     `json:"load_percent"`
	LoadValid      bool    `json:"load_valid"`
	// 剩余运行时间：两个来源分开给出，便于对照
	RuntimeSec       int       `json:"runtime_seconds"`        // 优先采用值（设备上报优先）
	RuntimeSource    string    `json:"runtime_source"`         // 优先采用值的来源
	RuntimeDeviceSec int       `json:"runtime_device_seconds"` // 设备上报值，-1 = 不可用
	RuntimeLocalSec  int       `json:"runtime_local_seconds"`  // 本地估算值，-1 = 不可用
	RuntimeBasis     string    `json:"runtime_basis"`          // 本地估算依据
	LoadPowerW       float64   `json:"load_power_w"`           // 估算所用的负载功率
	Cells            []float64 `json:"cell_voltages_v"`
	CellDeltaMv      float64   `json:"cell_delta_mv"`
	Health           string    `json:"battery_health"`
	RawHex           string    `json:"raw_hex,omitempty"`
}

func newSampleJSON(s *protocol.Sample, withRaw bool) sampleJSON {
	rt, src := s.RuntimeEstimate()
	ri := s.Runtime()
	cells := make([]float64, len(s.Cells))
	for i, v := range s.Cells {
		cells[i] = v
	}
	j := sampleJSON{
		Time:             s.Time.Format(time.RFC3339),
		Status:           s.Status,
		StatusCode:       s.StatusShort(),
		Online:           s.Online,
		Charging:         s.Charging,
		InputVoltage:     r3(s.InputVoltage),
		OutputVoltage:    r3(s.OutputVoltage),
		InputCurrent:     r3(s.InputCurrent),
		InputPower:       r2(s.InputPower()),
		BatteryVoltage:   r3(s.BatteryVoltage),
		ChargePercent:    s.ChargePercent,
		ChargeCurrent:    s.ChargeCurrent,
		LoadPercent:      s.LoadPercent,
		LoadValid:        s.LoadValid,
		RuntimeSec:       rt,
		RuntimeSource:    src,
		RuntimeDeviceSec: ri.DeviceSec,
		RuntimeLocalSec:  ri.LocalSec,
		RuntimeBasis:     ri.Basis,
		LoadPowerW:       r2(s.LoadPowerW()),
		Cells:            cells,
		CellDeltaMv:      r2(s.CellDelta()),
		Health:           s.Health(),
	}
	if withRaw {
		j.RawHex = s.RawHex()
	}
	return j
}

func printJSON(dev *hid.Device, s *protocol.Sample) {
	out := jsonOut{
		Device: deviceInfoFrom(dev),
		Sample: newSampleJSON(s, *fRaw),
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	enc.Encode(out)
}

func r3(v float64) float64 { return float64(int(v*1000+0.5)) / 1000 }
func r2(v float64) float64 { return float64(int(v*100+0.5)) / 100 }

// ---------------------------------------------------------------- 终端实时面板

// runConsole 终端实时面板。
// tray=true 时作为查看器轮询 Web 仪表盘（不占用第二个 UPS 句柄，单一监控源由 runWeb 负责）；
// tray=false 时独立打开 UPS 句柄采样。
func runConsole(tray bool) {
	if tray {
		runConsoleViewer()
		return
	}

	dev, err := openUPS()
	if err != nil {
		fmt.Fprintf(os.Stderr, "%s连接 UPS 失败: %v%s\n", cRed, err, cReset)
		fmt.Fprintf(os.Stderr, "请确认 UPS 已通过 USB 连接，或运行 -list 查看设备。\n")
		os.Exit(1)
	}
	defer dev.Close()

	di := deviceInfoFrom(dev)

	var cw *csv.Writer
	var cf *os.File
	if *fCSV != "" {
		cf, err = os.OpenFile(*fCSV, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
		if err != nil {
			fmt.Fprintf(os.Stderr, "无法打开 CSV: %v\n", err)
		} else {
			defer cf.Close()
			cw = csv.NewWriter(cf)
			defer cw.Flush()
			// 若文件为空则写入表头
			if st, e := cf.Stat(); e == nil && st.Size() == 0 {
				cw.Write([]string{"时间", "状态", "输入电压V", "输出/输入电流A", "功率W",
					"电池电压V", "电量%", "充电电流mA", "负载%", "电芯1V", "电芯2V",
					"电芯3V", "电芯4V", "压差mV", "剩余秒"})
			}
		}
	}

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)

	// 后台读取终端命令（输入 c 进入设置菜单；输入 q 退出）
	go stdinLoop()

	var (
		frames   int
		lastMode = protocol.ModeUnknown
		stable   int
		pending  = protocol.ModeUnknown
		events   []string
		rate     time.Time
		rateN    int
		fps      float64
	)
	rate = time.Now()

	tick := time.NewTicker(time.Duration(*fInterval) * time.Millisecond)
	defer tick.Stop()

	for {
		select {
		case <-sig:
			fmt.Printf("\n%s已停止监控。%s\n", cDim, cReset)
			return
		case <-tick.C:
		}

		raw, err := dev.Read(3000)
		if err != nil {
			// 设备可能断开，尝试重连
			dev.Close()
			time.Sleep(500 * time.Millisecond)
			if nd, e := openUPS(); e == nil {
				dev = nd
				di = deviceInfoFrom(nd)
				events = append(events, fmt.Sprintf("%s 设备已重新连接", time.Now().Format("15:04:05")))
			} else {
				events = append(events, fmt.Sprintf("%s 读取失败: %v", time.Now().Format("15:04:05"), err))
			}
			if len(events) > 6 {
				events = events[len(events)-6:]
			}
			continue
		}

		s, err := protocol.Parse(raw)
		if err != nil {
			events = append(events, fmt.Sprintf("%s 解析失败: %v", time.Now().Format("15:04:05"), err))
			continue
		}
		frames++
		rateN++
		di.applyVersion(s.Version) // 固件/硬件/协议版本来自遥测帧头
		if elapsed := time.Since(rate).Seconds(); elapsed >= 5 {
			fps = float64(rateN) / elapsed
			rate, rateN = time.Now(), 0
		}

		// 状态去抖：连续 3 次一致才确认切换
		if s.Mode != lastMode {
			if s.Mode == pending {
				stable++
				if stable >= 3 {
					events = append(events, fmt.Sprintf("%s 状态切换: %s",
						time.Now().Format("15:04:05"), s.Status))
					lastMode = s.Mode
					stable = 0
					pending = protocol.ModeUnknown
				}
			} else {
				pending = s.Mode
				stable = 1
			}
		} else {
			pending = protocol.ModeUnknown
			stable = 0
		}
		if len(events) > 6 {
			events = events[len(events)-6:]
		}

		// 配置菜单期间暂停面板刷新与保护评估，避免与菜单输入互相干扰
		if atomic.LoadInt32(&consolePaused) != 0 {
			continue
		}

		if cw != nil {
			rt, _ := s.RuntimeEstimate()
			cw.Write([]string{
				s.Time.Format("2006-01-02 15:04:05"), s.StatusShort(),
				fmt.Sprintf("%.3f", s.InputVoltage), fmt.Sprintf("%.3f", s.InputCurrent),
				fmt.Sprintf("%.2f", s.InputPower()), fmt.Sprintf("%.3f", s.BatteryVoltage),
				fmt.Sprintf("%d", s.ChargePercent), fmt.Sprintf("%.0f", s.ChargeCurrent),
				fmt.Sprintf("%d", s.LoadPercent),
				fmt.Sprintf("%.3f", s.Cells[0]), fmt.Sprintf("%.3f", s.Cells[1]),
				fmt.Sprintf("%.3f", s.Cells[2]), fmt.Sprintf("%.3f", s.Cells[3]),
				fmt.Sprintf("%.1f", s.CellDelta()), fmt.Sprintf("%d", rt),
			})
			cw.Flush()
		}

		// 低电量自动保护：电池供电且电量持续低于阈值时执行关机/睡眠/休眠
		if gLowBattery != nil && gLowBattery.enabled {
			if fire, msg := gLowBattery.feed(s); fire {
				events = append(events, fmt.Sprintf("%s %s", time.Now().Format("15:04:05"), msg))
				if cw != nil {
					cw.Flush()
				}
				render(di, s, frames, fps, events)
				_ = powerAction(*fAction)
				return
			}
		}

		if *fJSON {
			b, _ := json.Marshal(newSampleJSON(s, *fRaw))
			fmt.Println(string(b))
			continue
		}

		render(di, s, frames, fps, events)
	}
}

// ---------------------------------------------------------------- 渲染

func render(di deviceInfo, s *protocol.Sample, frames int, fps float64, events []string) {
	var b strings.Builder
	b.WriteString("\033[H\033[2J") // 归位并清屏

	// 标题
	b.WriteString(cBold + cCyan)
	b.WriteString("  UGREEN US3000 UPS 实时监控")
	b.WriteString(cReset + cDim)
	fmt.Fprintf(&b, "                      %s %s  固件 %s  序列号 %s\n",
		di.Product, fmt.Sprintf("VID:%s PID:%s", di.VendorID, di.ProductID),
		di.Firmware, di.Serial)
	b.WriteString(cReset)
	fmt.Fprintf(&b, "  %sUSB %s  ·  硬件 %s  ·  私有协议 %s%s\n",
		cDim, di.USBVersion, di.Hardware, di.Protocol, cReset)
	b.WriteString(cDim + "  " + strings.Repeat("─", 76) + "\n" + cReset)

	// 状态行
	statusColor := cGreen
	statusIcon := "●"
	if s.Mode == protocol.ModeBattery {
		statusColor = cRed
		statusIcon = "▲"
	} else if s.Charging {
		statusColor = cYellow
		statusIcon = "◆"
	} else if s.Mode == protocol.ModeUnknown {
		statusColor = cDim
		statusIcon = "?"
	}
	fmt.Fprintf(&b, "  %s%s %s%s   %s[%s]%s\n",
		statusColor, statusIcon, pad(s.Status, 34), cReset, cDim, s.StatusShort(), cReset)

	fmt.Fprintf(&b, "  %s采样时间%s %s    %s第 %s 帧%s",
		cDim, cReset, s.Time.Format("2006-01-02 15:04:05"), cDim, fmtFrames(frames), cReset)
	if fps > 0 {
		fmt.Fprintf(&b, "    %s%.1f 帧/秒%s", cDim, fps, cReset)
	}
	if up := int(time.Since(runStart).Seconds()); up > 0 {
		fmt.Fprintf(&b, "    %s已运行 %s%s", cDim, fmtDuration(up), cReset)
	}
	b.WriteString("\n\n")

	// 电力
	b.WriteString(section("电力"))
	loadStr := "—"
	if s.LoadValid {
		loadStr = fmt.Sprintf("%d %%", s.LoadPercent)
	}
	outStr := fmt.Sprintf("%.3f V", s.OutputVoltage)
	if s.Mode != protocol.ModeBattery {
		outStr = cDim + "仅电池供电时上报" + cReset
	}
	kv2(&b, "输入电压", fmt.Sprintf("%.3f V", s.InputVoltage),
		"输入电流", fmt.Sprintf("%.3f A", s.InputCurrent))
	kv2(&b, "输入功率", fmt.Sprintf("%.2f W", s.InputPower()), "负载", loadStr)
	kv2(&b, "输出电压", outStr, "副测点电压", fmt.Sprintf("%.3f V", s.InputVoltage1))

	// 电池
	b.WriteString(section("电池"))
	bar := barString(s.ChargePercent, 100, 20)
	fmt.Fprintf(&b, "  %s%s%s %s%d%%%s  %s%s%s\n",
		cDim, pad("电量", 12), cReset, cBold+chargeColor(s.ChargePercent), s.ChargePercent, cReset,
		chargeColor(s.ChargePercent), bar, cReset)
	kv2(&b, "电池电压", fmt.Sprintf("%.3f V", s.BatteryVoltage),
		"电芯合计", fmt.Sprintf("%.3f V", s.CellSum()))
	chgStr := fmt.Sprintf("%.0f mA", s.ChargeCurrent)
	if !s.Charging && s.ChargeCurrent == 0 {
		chgStr = cDim + "0 mA（未充电）" + cReset
	}
	kv2(&b, "充电电流", chgStr, "标称容量", "43.0 Wh")
	// 剩余续航：设备上报与本地估算并列（设备只在电池供电时给值）
	ri := s.Runtime()
	devStr := cDim + "—（需电池供电）" + cReset
	if ri.DeviceSec > 0 {
		devStr = fmtDuration(ri.DeviceSec)
	}
	localStr := cDim + "—" + cReset
	if ri.LocalSec > 0 {
		localStr = fmtDuration(ri.LocalSec)
	}
	kv2(&b, "设备续航", devStr, "本地估算", localStr)
	fmt.Fprintf(&b, "  %s估算依据：%s%s\n", cDim, ri.Basis, cReset)
	kv2(&b, "电池类型", "4S 锂离子", "硬件版本", di.Hardware)

	// 电芯
	b.WriteString(section("电芯电压 (4S)"))
	for i, v := range s.Cells {
		col := cGreen
		if v < 3.3 {
			col = cRed
		} else if v < 3.6 || v > 4.25 {
			col = cYellow
		}
		fmt.Fprintf(&b, "  %s%s%s %s%.3f V%s  %s%s%s\n",
			cDim, pad(fmt.Sprintf("电芯 %d", i+1), 12), cReset,
			col, v, cReset, col, barString(int(v*1000), 4200, 16), cReset)
	}
	delta := s.CellDelta()
	dcol := cGreen
	if delta > 150 {
		dcol = cRed
	} else if delta > 80 {
		dcol = cYellow
	}
	kv2(&b, "压差", fmt.Sprintf("%s%.0f mV%s", dcol, delta, cReset),
		"均衡评估", s.Health())

	// 低电量自动保护：在主面板常驻显示当前配置（与网页端一致）
	if gLowBattery != nil {
		en, low, act := gLowBattery.Snapshot()
		b.WriteString(section("低电量自动保护"))
		var status string
		if en {
			status = fmt.Sprintf("已启用（电量 < %d%% 时 %s）", low, actionName(act))
		} else {
			status = fmt.Sprintf("已禁用（电量 < %d%% 时 %s）", low, actionName(act))
		}
		dot := cDim + "○" + cReset
		if en {
			dot = cGreen + "●" + cReset
		}
		fmt.Fprintf(&b, "  %s %s%s%s\n", dot, cBold, status, cReset)
		asState := cDim + "已禁用" + cReset
		if gAutostart.Load() {
			asState = cGreen + "已启用" + cReset
		}
		fmt.Fprintf(&b, "  %s开机自启%s %s\n", cDim, cReset, asState)
	}

	// 事件
	if len(events) > 0 {
		b.WriteString(section("事件"))
		for _, e := range events {
			fmt.Fprintf(&b, "  %s· %s%s\n", cDim, e, cReset)
		}
	}

	if *fRaw {
		b.WriteString(section("原始帧"))
		fmt.Fprintf(&b, "  %s%s%s\n", cDim, s.RawHex(), cReset)
	}

	if gTrayMode {
		b.WriteString("\n  " + cDim + "按 c 进入设置 · 关闭窗口将最小化到托盘 · 右键托盘图标可退出/打开界面" + cReset + "\n")
	} else {
		b.WriteString("\n  " + cDim + "按 c 进入设置 · Ctrl+C 退出" + cReset + "\n")
	}
	fmt.Print(b.String())
}

// ---------------------------------------------------------------- 终端设置菜单

// stdinLoop 持续读取终端输入行，识别交互命令。
func stdinLoop() {
	r := bufio.NewReader(os.Stdin)
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		switch strings.TrimSpace(line) {
		case "c", "config", "C":
			configMenu(r)
		case "q", "Q":
			fmt.Println("\n收到退出指令，正在停止…")
			os.Exit(0)
		}
	}
}

// configMenu 在终端中交互式修改低电量保护设置，并持久化到配置文件。
func configMenu(r *bufio.Reader) {
	atomic.StoreInt32(&consolePaused, 1)
	defer atomic.StoreInt32(&consolePaused, 0)
	fmt.Print("\033[2J\033[H")

	as := gAutostart.Load()
	for {
		en, low, act := gLowBattery.Snapshot()
		fmt.Printf("\n%s低电量自动保护 · 设置%s\n\n", cBold+cCyan, cReset)
		status := "已禁用"
		if en {
			status = fmt.Sprintf("已启用（电量 < %d%% 时 %s）", low, actionName(act))
		}
		fmt.Printf("  当前状态: %s%s%s\n", cBold, status, cReset)
		fmt.Printf("  开机自启: %s%s%s\n\n", cBold, map[bool]string{true: "已启用", false: "已禁用"}[as], cReset)
		fmt.Printf("  %s1%s) 修改电量阈值（当前 %d%%）\n", cGreen, cReset, low)
		fmt.Printf("  %s2%s) 修改动作（当前 %s）\n", cGreen, cReset, actionName(act))
		fmt.Printf("  %s3%s) %s保护\n", cGreen, cReset, map[bool]string{true: "禁用", false: "启用"}[en])
		fmt.Printf("  %s4%s) %s开机自启（当前 %s）\n", cGreen, cReset, map[bool]string{true: "禁用", false: "启用"}[as], map[bool]string{true: "已启用", false: "已禁用"}[as])
		fmt.Printf("  %s5%s) 保存并返回\n", cGreen, cReset)
		fmt.Printf("  %sq%s) 不保存退出\n\n", cYellow, cReset)
		fmt.Printf("  请选择: ")

		line, _ := r.ReadString('\n')
		switch strings.TrimSpace(line) {
		case "1":
			fmt.Printf("  请输入电量阈值 (1-100，0=禁用): ")
			t, _ := r.ReadString('\n')
			n, err := strconv.Atoi(strings.TrimSpace(t))
			if err != nil || n < 0 || n > 100 {
				fmt.Printf("  %s无效输入%s\n", cRed, cReset)
				time.Sleep(900 * time.Millisecond)
				continue
			}
			gLowBattery.Configure(true, n, act)
			fmt.Printf("  %s已设为 %d%%（未保存，按 4 保存）%s\n", cGreen, n, cReset)
			time.Sleep(700 * time.Millisecond)
		case "2":
			fmt.Printf("  选择动作: %s1%s=关机 %s2%s=睡眠 %s3%s=休眠 %s4%s=仅提示 : ",
				cGreen, cReset, cGreen, cReset, cGreen, cReset, cGreen, cReset)
			a, _ := r.ReadString('\n')
			var na string
			switch strings.TrimSpace(a) {
			case "1":
				na = "shutdown"
			case "2":
				na = "sleep"
			case "3":
				na = "hibernate"
			case "4":
				na = "none"
			default:
				fmt.Printf("  %s无效选择%s\n", cRed, cReset)
				time.Sleep(900 * time.Millisecond)
				continue
			}
			gLowBattery.Configure(en, low, na)
			fmt.Printf("  %s动作已设为 %s（未保存，按 4 保存）%s\n", cGreen, actionName(na), cReset)
			time.Sleep(700 * time.Millisecond)
		case "3":
			if en {
				gLowBattery.Configure(false, low, act)
				fmt.Printf("  %s保护已禁用%s\n", cYellow, cReset)
			} else {
				nl := low
				if nl == 0 {
					nl = 20
				}
				gLowBattery.Configure(true, nl, act)
				fmt.Printf("  %s保护已启用（阈值 %d%%）%s\n", cGreen, nl, cReset)
			}
			time.Sleep(700 * time.Millisecond)
		case "4":
			as = !as
			fmt.Printf("  %s开机自启已%s%s\n", cGreen, map[bool]string{true: "启用", false: "禁用"}[as], cReset)
			time.Sleep(700 * time.Millisecond)
		case "5":
			_, low2, act2 := gLowBattery.Snapshot()
			if err := saveConfig(AppConfig{Low: low2, Action: act2, Autostart: as}); err != nil {
				fmt.Printf("  %s保存失败: %v%s\n", cRed, err, cReset)
				time.Sleep(900 * time.Millisecond)
				continue
			}
			gAutostart.Store(as)
			if err := setAutostart(as); err != nil {
				fmt.Printf("  %s注册表写入失败: %v%s\n", cRed, err, cReset)
				time.Sleep(900 * time.Millisecond)
				continue
			}
			fmt.Printf("  %s已保存到 %s（开机自启：%s）%s\n", cGreen, configPath,
				map[bool]string{true: "已启用", false: "已禁用"}[as], cReset)
			time.Sleep(700 * time.Millisecond)
			fmt.Print("\033[2J\033[H")
			return
		case "q", "Q", "":
			fmt.Print("\033[2J\033[H")
			return
		}
	}
}

func section(name string) string {
	fill := 76 - displayWidth(name)
	if fill < 4 {
		fill = 4
	}
	return fmt.Sprintf("\n  %s%s%s  %s\n", cBold+cBlue, name, cReset,
		cDim+strings.Repeat("─", fill)+cReset)
}

// kv2 输出一行两列：键 + 值 + 键 + 值，按实际显示宽度对齐。
func kv2(b *strings.Builder, k1, v1, k2, v2 string) {
	const valueWidth = 22
	b.WriteString("  " + cDim + pad(k1, 12) + cReset + v1)
	if w := displayWidth(v1); w < valueWidth {
		b.WriteString(strings.Repeat(" ", valueWidth-w))
	}
	b.WriteString(cDim + pad(k2, 12) + cReset + v2 + "\n")
}

// displayWidth 计算字符串的终端显示宽度：
// 忽略 ANSI 转义序列（不占列），中日韩等宽字符按 2 列计。
func displayWidth(s string) int {
	w := 0
	for i := 0; i < len(s); {
		// CSI 序列：ESC [ ... 终止符(0x40–0x7E)
		if s[i] == 0x1b && i+1 < len(s) && s[i+1] == '[' {
			j := i + 2
			for j < len(s) && (s[j] < 0x40 || s[j] > 0x7E) {
				j++
			}
			if j < len(s) {
				j++ // 跳过终止符
			}
			i = j
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		if r > 0x2E80 {
			w += 2 // CJK 全角
		} else {
			w++
		}
		i += size
	}
	return w
}

// pad 按显示宽度在右侧补空格
func pad(s string, width int) string {
	if w := displayWidth(s); w < width {
		return s + strings.Repeat(" ", width-w)
	}
	return s
}

func barString(v, max, width int) string {
	if max <= 0 {
		max = 100
	}
	filled := v * width / max
	if filled > width {
		filled = width
	}
	if filled < 0 {
		filled = 0
	}
	return strings.Repeat("█", filled) + cDim + strings.Repeat("░", width-filled) + cReset
}

func chargeColor(p int) string {
	switch {
	case p >= 60:
		return cGreen
	case p >= 30:
		return cYellow
	default:
		return cRed
	}
}

// fmtDuration 把秒数格式化为可读时长。
// 程序按年运行也不罕见，所以超过一天要按天/年折算，别显示成 "8760 小时 0 分"。
func fmtDuration(sec int) string {
	if sec < 0 {
		return "—"
	}
	d := sec / 86400
	h := (sec % 86400) / 3600
	m := (sec % 3600) / 60
	s := sec % 60
	switch {
	case d >= 365:
		return fmt.Sprintf("%d 年 %d 天", d/365, d%365)
	case d > 0:
		return fmt.Sprintf("%d 天 %d 小时", d, h)
	case h > 0:
		return fmt.Sprintf("%d 小时 %d 分", h, m)
	case m > 0:
		return fmt.Sprintf("%d 分 %d 秒", m, s)
	default:
		return fmt.Sprintf("%d 秒", s)
	}
}

// groupDigits 给整数加千分位（第 1234567 帧 → 1,234,567），长时间运行时更易读。
func groupDigits(n int) string {
	s := strconv.Itoa(n)
	neg := strings.HasPrefix(s, "-")
	if neg {
		s = s[1:]
	}
	var sb strings.Builder
	for i, c := range s {
		if i > 0 && (len(s)-i)%3 == 0 {
			sb.WriteByte(',')
		}
		sb.WriteRune(c)
	}
	if neg {
		return "-" + sb.String()
	}
	return sb.String()
}

// fmtFrames 把累计帧数格式化为适合"运行数年"的读法。
//
// 按 1 Hz 采样，1 亿帧约等于 3.2 年；到那个量级后 9 位数字再怎么加千分位也难一眼读出
// 数量级，因此超过 1 亿改用「亿」，其余保持千分位精确值。程序按 64 位 int 计数，
// 即使跑上百年也不会溢出。
func fmtFrames(n int) string {
	if n < 0 {
		return "—"
	}
	if n >= 100000000 { // 1e8 帧 ≈ 3.17 年 @1Hz
		return fmt.Sprintf("%.2f 亿", float64(n)/1e8)
	}
	return groupDigits(n)
}

// ---------------------------------------------------------------- 托盘模式：控制台查看器

// statusResp 对应 Web 接口 /api/status 的响应结构。
type statusResp struct {
	Device deviceInfo  `json:"device"`
	Sample *sampleJSON `json:"sample"`
	Frames int         `json:"frames"`
	Events []string    `json:"events"`
	Error  string      `json:"error"`
}

// 与协议层状态字节对应的取值，用于将 Web 返回的紧凑状态码还原为 RawStatus。
const (
	vStatusOL     byte = 0x26
	vStatusOLCHRG byte = 0x36
	vStatusOB     byte = 0x21
)

// runConsoleViewer 在托盘模式下轮询 Web 仪表盘，渲染与独立模式一致的控制台面板。
// 不打开自己的 UPS 句柄，避免与 Web 监控争用设备（单一监控源由 runWeb 负责）。
func runConsoleViewer() {
	go stdinLoop()

	tick := time.NewTicker(time.Duration(*fInterval) * time.Millisecond)
	defer tick.Stop()
	var (
		rate  = time.Now()
		rateN int
		fps   float64
	)
	for range tick.C {
		// frames 直接取 Web 服务的累计帧数：它是真正的解析帧计数，
		// 比查看器本地数轮询次数更准，也能跨越查看器重启。
		s, di, evs, frames, err := pollStatus()
		if err != nil || s == nil {
			continue
		}
		rateN++
		if elapsed := time.Since(rate).Seconds(); elapsed >= 5 {
			fps = float64(rateN) / elapsed
			rate, rateN = time.Now(), 0
		}
		events := evs
		if len(events) > 6 {
			events = events[len(events)-6:]
		}
		if atomic.LoadInt32(&consolePaused) != 0 {
			continue
		}
		if *fJSON {
			b, _ := json.Marshal(newSampleJSON(s, *fRaw))
			fmt.Println(string(b))
			continue
		}
		render(di, s, frames, fps, events)
	}
}

// pollStatus 从本地 Web 仪表盘拉取最新状态。
func pollStatus() (*protocol.Sample, deviceInfo, []string, int, error) {
	resp, err := http.Get(fmt.Sprintf("http://localhost:%d/api/status", gWebPort))
	if err != nil {
		return nil, deviceInfo{}, nil, 0, err
	}
	defer resp.Body.Close()
	var sr statusResp
	if err := json.NewDecoder(resp.Body).Decode(&sr); err != nil {
		return nil, deviceInfo{}, nil, 0, err
	}
	if sr.Sample == nil {
		return nil, sr.Device, sr.Events, sr.Frames, fmt.Errorf("设备未就绪: %s", sr.Error)
	}
	return viewerSample(*sr.Sample), sr.Device, sr.Events, sr.Frames, nil
}

// viewerSample 将 Web 接口返回的 JSON 样本映射回 protocol.Sample，供控制台面板渲染。
func viewerSample(sj sampleJSON) *protocol.Sample {
	s := &protocol.Sample{
		Time:           parseTimeSafe(sj.Time),
		Online:         sj.Online,
		Charging:       sj.Charging,
		Status:         sj.Status,
		InputVoltage1:  sj.InputVoltage,
		InputVoltage:   sj.InputVoltage,
		OutputVoltage:  sj.OutputVoltage,
		BatteryVoltage: sj.BatteryVoltage,
		InputCurrent:   sj.InputCurrent,
		ChargeCurrent:  sj.ChargeCurrent,
		LoadPercent:    sj.LoadPercent,
		LoadValid:      sj.LoadValid,
		ChargePercent:  sj.ChargePercent,
		// RuntimeSec 只接受「设备上报」值：Runtime() 用它当设备上报值，
		// 若把本地估算塞进来会被误标成固件上报，所以估算值为 -1 时这里也置 -1。
		RuntimeSec: sj.RuntimeDeviceSec,
	}
	// OB 模式下 InputCurrent 即电池放电电流，供续航估算复用
	s.BatteryCurrent = sj.InputCurrent
	for i := 0; i < len(sj.Cells) && i < len(s.Cells); i++ {
		s.Cells[i] = sj.Cells[i]
	}
	switch sj.StatusCode {
	case "OL":
		s.Mode, s.RawStatus = protocol.ModeOnline, vStatusOL
	case "OL CHRG":
		s.Mode, s.RawStatus = protocol.ModeOnline, vStatusOLCHRG
	case "OB":
		s.Mode, s.RawStatus = protocol.ModeBattery, vStatusOB
	default:
		s.Mode = protocol.ModeUnknown
	}
	return s
}

func parseTimeSafe(t string) time.Time {
	if t == "" {
		return time.Now()
	}
	if parsed, err := time.Parse(time.RFC3339, t); err == nil {
		return parsed
	}
	return time.Now()
}
