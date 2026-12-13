package display

import (
	"bytes"
	"fmt"
	"net"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"KernelView-Go/gather"
	"golang.org/x/term"
)

type EventType int

const (
	Tick EventType = iota
	Key
	PackageUpdate
	VirtUpdate
)

type Event struct {
	Type EventType
	Char byte
	Str  string
}

type LiveDisplay struct {
	tracker       *gather.LiveTracker
	static        *gather.SystemInfo
	isFast        bool
	tab           string
	termWidth     int
	termHeight    int
	peakRx        float64
	peakTx        float64
	peakDiskRead  float64
	peakDiskWrite float64
	renderBuf     bytes.Buffer
	needClear     bool
	logOffset     int
	logFilter     string
}

// StartLiveDashboard launches the clean, aesthetic live dashboard
func StartLiveDashboard(isFast bool) {
	fd := int(os.Stdin.Fd())
	var oldState *term.State
	var errRaw error

	restored := false
	cleanup := func() {
		if !restored {
			restored = true
			if oldState != nil {
				_ = term.Restore(fd, oldState)
			}
			fmt.Print("\033[?25h\033[?1049l\033[0m") // Show cursor, exit alternate screen, reset
		}
	}
	defer cleanup()

	defer func() {
		if r := recover(); r != nil {
			cleanup()
			fmt.Printf("\r\nKernelView encountered an error: %v\r\n", r)
		}
	}()

	// Alternate screen buffer, clear screen, home cursor, hide cursor
	fmt.Print("\033[?1049h\033[2J\033[H\033[?25l")

	// Set raw mode
	oldState, errRaw = term.MakeRaw(fd)
	if errRaw != nil {
		oldState = nil
	}

	// Trap signals to cleanly restore terminal
	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGQUIT)
	defer signal.Stop(sigChan)

	go func() {
		<-sigChan
		cleanup()
		os.Exit(0)
	}()

	events := make(chan Event, 32)
	tracker := gather.NewLiveTracker()
	staticInfo := gather.GetSystemInfo(true)
	staticInfo.Packages = "Loading..."

	// Background package count resolver (thread-safe via event loop)
	go func() {
		defer func() { _ = recover() }()
		pkgs := gather.GetPackageCounts()
		if pkgs != "" && pkgs != "N/A" {
			events <- Event{Type: PackageUpdate, Str: pkgs}
		}
	}()

	// Background virtualization resolver
	go func() {
		defer func() { _ = recover() }()
		virt := gather.GetVirtualization()
		if virt != "" {
			events <- Event{Type: VirtUpdate, Str: virt}
		}
	}()

	// Input reader with ANSI escape sequence support (arrows, tab, shift-tab)
	go func() {
		defer func() { _ = recover() }()
		var buf [16]byte
		for {
			n, err := os.Stdin.Read(buf[:])
			if err != nil || n == 0 {
				return
			}
			if n == 1 {
				events <- Event{Type: Key, Char: buf[0]}
			} else if n == 3 && buf[0] == 0x1b && buf[1] == '[' {
				switch buf[2] {
				case 'A': // Up arrow
					events <- Event{Type: Key, Str: "up"}
				case 'B': // Down arrow
					events <- Event{Type: Key, Str: "down"}
				case 'C': // Right arrow
					events <- Event{Type: Key, Str: "right"}
				case 'D': // Left arrow
					events <- Event{Type: Key, Str: "left"}
				case 'Z': // Shift-Tab
					events <- Event{Type: Key, Str: "prev_tab"}
				case 'H': // Home
					events <- Event{Type: Key, Str: "home"}
				case 'F': // End
					events <- Event{Type: Key, Str: "end"}
				}
			}
		}
	}()

	// Live ticker (adaptive: 200ms in fast mode, 350ms standard with anti-jitter damping)
	tickInterval := 350 * time.Millisecond
	if isFast {
		tickInterval = 200 * time.Millisecond
	}
	ticker := time.NewTicker(tickInterval)
	defer ticker.Stop()
	done := make(chan struct{})
	defer close(done)

	go func() {
		defer func() { _ = recover() }()
		for {
			select {
			case <-done:
				return
			case <-ticker.C:
				events <- Event{Type: Tick}
			}
		}
	}()

	ld := &LiveDisplay{
		tracker:   tracker,
		static:    staticInfo,
		isFast:    isFast,
		tab:       "dashboard",
		needClear: true,
		logFilter: "ALL",
	}

	ld.updateSize()
	ld.render()

	tabOrder := []string{"dashboard", "processes", "network", "cores", "disk", "logs"}

	for ev := range events {
		switch ev.Type {
		case Key:
			char := ev.Char
			str := ev.Str

			if char == 'q' || char == 'Q' || char == 3 || char == 0x1b { // 3 = Ctrl+C, 0x1b = Esc
				return
			}

			// Dedicated interactive controls when inside the Logs tab
			if ld.tab == "logs" {
				if char == 'f' || char == 'F' {
					switch ld.logFilter {
					case "ALL":
						ld.logFilter = "ERR"
					case "ERR":
						ld.logFilter = "WARN+ERR"
					case "WARN+ERR":
						ld.logFilter = "INFO"
					default:
						ld.logFilter = "ALL"
					}
					ld.logOffset = 0
					ld.needClear = true
					ld.render()
					continue
				} else if str == "up" || char == 'k' || char == 'K' {
					ld.logOffset++
					ld.needClear = true
					ld.render()
					continue
				} else if str == "down" || char == 'j' || char == 'J' {
					if ld.logOffset > 0 {
						ld.logOffset--
					}
					ld.needClear = true
					ld.render()
					continue
				} else if str == "home" || char == 'g' {
					ld.logOffset = 9999
					ld.needClear = true
					ld.render()
					continue
				} else if str == "end" || char == 'G' {
					ld.logOffset = 0
					ld.needClear = true
					ld.render()
					continue
				}
			}

			currentIdx := 0
			for i, t := range tabOrder {
				if t == ld.tab {
					currentIdx = i
					break
				}
			}

			tabChanged := false
			if char == '\t' || str == "right" || char == 'l' || char == 'L' {
				ld.tab = tabOrder[(currentIdx+1)%len(tabOrder)]
				tabChanged = true
			} else if str == "left" || str == "prev_tab" || char == 'h' || char == 'H' {
				ld.tab = tabOrder[(currentIdx-1+len(tabOrder))%len(tabOrder)]
				tabChanged = true
			} else {
				switch char {
				case '1', 'd', 'D':
					if ld.tab != "dashboard" {
						ld.tab = "dashboard"
						tabChanged = true
					}
				case '2', 'p', 'P':
					if ld.tab != "processes" {
						ld.tab = "processes"
						tabChanged = true
					}
				case '3', 'n', 'N':
					if ld.tab != "network" {
						ld.tab = "network"
						tabChanged = true
					}
				case '4', 'c', 'C':
					if ld.tab != "cores" {
						ld.tab = "cores"
						tabChanged = true
					}
				case '5', 'i', 'I':
					if ld.tab != "disk" {
						ld.tab = "disk"
						tabChanged = true
					}
				case '6', 's', 'S', 'o', 'O':
					if ld.tab != "logs" {
						ld.tab = "logs"
						tabChanged = true
					}
				}
			}

			if tabChanged {
				ld.logOffset = 0
				ld.needClear = true
			}
		case PackageUpdate:
			ld.static.Packages = ev.Str
		case VirtUpdate:
			ld.static.Virtualization = ev.Str
		}

		ld.updateSize()
		ld.render()
	}
}

func (ld *LiveDisplay) updateSize() {
	w, h, err := term.GetSize(int(os.Stdout.Fd()))
	if err == nil && w > 0 && h > 0 {
		if w != ld.termWidth || h != ld.termHeight {
			ld.termWidth = w
			ld.termHeight = h
			ld.needClear = true
		}
	} else {
		if ld.termWidth == 0 {
			ld.termWidth = 80
			ld.termHeight = 24
		}
	}
}

func (ld *LiveDisplay) renderWarningScreen(theme Theme) {
	boxWidth := 46
	if ld.termWidth < boxWidth {
		boxWidth = ld.termWidth - 2
		if boxWidth < 10 {
			boxWidth = 10
		}
	}

	lines := []string{
		"",
		"  ⚠️   Terminal Size Too Constrained",
		"",
		fmt.Sprintf("  Current Size: %d x %d", ld.termWidth, ld.termHeight),
		"  Required Min: 60 x 15",
		"",
		"  Please enlarge your terminal window",
		"  or decrease font zoom to restore dashboard.",
		"",
		"  Press [Q] to quit.",
	}

	box := drawBox("Warning", lines, boxWidth, len(lines)+2, theme)
	padY := (ld.termHeight - len(box)) / 2
	var allRows []string
	for i := 0; i < padY; i++ {
		allRows = append(allRows, "")
	}
	for _, l := range box {
		padX := (ld.termWidth - boxWidth) / 2
		if padX < 0 {
			padX = 0
		}
		allRows = append(allRows, strings.Repeat(" ", padX)+l)
	}

	if len(allRows) > ld.termHeight {
		allRows = allRows[:ld.termHeight]
	}

	ld.renderBuf.Reset()
	ld.renderBuf.WriteString("\033[?2026h")
	if ld.needClear {
		ld.renderBuf.WriteString("\033[2J\033[H")
		ld.needClear = false
	} else {
		ld.renderBuf.WriteString("\033[H")
	}
	for i, row := range allRows {
		if i > 0 {
			ld.renderBuf.WriteString("\r\n")
		}
		ld.renderBuf.WriteString(row)
		ld.renderBuf.WriteString("\033[K")
	}
	ld.renderBuf.WriteString("\033[J\033[?2026l")
	os.Stdout.Write(ld.renderBuf.Bytes())
}

func (ld *LiveDisplay) render() {
	distroKey := getDistroKey()
	theme := GetThemeForDistro(distroKey, false)

	if ld.termWidth < 60 || ld.termHeight < 15 {
		ld.renderWarningScreen(theme)
		return
	}

	ld.tracker.SetLogsActive(ld.tab == "logs")
	metrics, err := ld.tracker.GetMetrics()
	if err != nil {
		return
	}

	// Update peak network and disk rates
	if metrics.NetRxSpeed > ld.peakRx {
		ld.peakRx = metrics.NetRxSpeed
	}
	if metrics.NetTxSpeed > ld.peakTx {
		ld.peakTx = metrics.NetTxSpeed
	}
	if metrics.DiskReadSpeed > ld.peakDiskRead {
		ld.peakDiskRead = metrics.DiskReadSpeed
	}
	if metrics.DiskWriteSpeed > ld.peakDiskWrite {
		ld.peakDiskWrite = metrics.DiskWriteSpeed
	}

	headerRows := ld.getHeaderRows(theme)
	withFooterBlank := ld.termHeight >= 26
	footerRows := ld.getFooterRows(theme, withFooterBlank)

	availableHeight := ld.termHeight - len(headerRows) - len(footerRows)
	if availableHeight < 8 {
		availableHeight = 8
	}

	var contentRows []string
	switch ld.tab {
	case "processes":
		contentRows = ld.renderProcesses(metrics, theme, availableHeight)
	case "network":
		contentRows = ld.renderNetwork(metrics, theme, availableHeight)
	case "cores":
		contentRows = ld.renderCores(metrics, theme, availableHeight)
	case "disk":
		contentRows = ld.renderDisk(metrics, theme, availableHeight)
	case "logs":
		contentRows = ld.renderLogs(metrics, theme, availableHeight)
	default:
		contentRows = ld.renderDashboard(metrics, theme, availableHeight)
	}

	if len(contentRows) > availableHeight {
		contentRows = contentRows[:availableHeight]
	}

	allRows := make([]string, 0, len(headerRows)+len(contentRows)+len(footerRows))
	allRows = append(allRows, headerRows...)
	allRows = append(allRows, contentRows...)
	allRows = append(allRows, footerRows...)

	if len(allRows) > ld.termHeight {
		allRows = allRows[:ld.termHeight]
	}

	ld.renderBuf.Reset()
	ld.renderBuf.WriteString("\033[?2026h")
	if ld.needClear {
		ld.renderBuf.WriteString("\033[2J\033[H")
		ld.needClear = false
	} else {
		ld.renderBuf.WriteString("\033[H")
	}
	for i, row := range allRows {
		if i > 0 {
			ld.renderBuf.WriteString("\r\n")
		}
		ld.renderBuf.WriteString(row)
		ld.renderBuf.WriteString("\033[K")
	}
	ld.renderBuf.WriteString("\033[J\033[?2026l")

	os.Stdout.Write(ld.renderBuf.Bytes())
}

// -------------------------------------------------------------
// Header & Footer
// -------------------------------------------------------------

func (ld *LiveDisplay) getHeaderRows(theme Theme) []string {
	w := ld.termWidth
	var rows []string

	// 1. Top Brand Banner with Distro & Clock
	nowStr := time.Now().Format("15:04:05")
	brand := " ◈ KERNELVIEW LIVE ◈ "

	var metaStr string
	if w >= 85 {
		metaStr = fmt.Sprintf(" %s │ %s │ %s ", ld.static.OS, ld.static.Kernel, nowStr)
	} else if w >= 65 {
		metaStr = fmt.Sprintf(" %s │ %s ", ld.static.OS, nowStr)
	} else {
		metaStr = fmt.Sprintf(" %s ", nowStr)
	}

	brandLen := visualLen(brand)
	metaLen := visualLen(metaStr)
	fillLen := w - brandLen - metaLen
	if fillLen < 0 {
		metaStr = fmt.Sprintf(" %s ", nowStr)
		metaLen = visualLen(metaStr)
		fillLen = w - brandLen - metaLen
		if fillLen < 0 {
			metaStr = ""
			fillLen = w - brandLen
		}
	}
	if fillLen < 0 {
		fillLen = 0
	}

	topBanner := fmt.Sprintf("%s\033[1;7m%s\033[0m\033[38;5;238m%s\033[0m\033[38;5;244m%s\033[0m",
		theme.Accent, brand, strings.Repeat("─", fillLen), metaStr)
	rows = append(rows, topBanner)

	// 2. Navigation Tabs (Pill Buttons)
	type tabItem struct {
		id    string
		full  string
		short string
	}
	tabDefs := []tabItem{
		{"dashboard", "1. DASHBOARD", "1. DASH"},
		{"processes", "2. PROCESSES", "2. PROC"},
		{"network", "3. NETWORK", "3. NET"},
		{"cores", "4. CPU CORES", "4. CORES"},
		{"disk", "5. DISK / IO", "5. DISK"},
		{"logs", "6. LOGS", "6. LOGS"},
	}

	var tabStrs []string
	useShort := w < 105
	for _, t := range tabDefs {
		label := t.full
		if useShort {
			label = t.short
		}
		if ld.tab == t.id {
			tabStrs = append(tabStrs, fmt.Sprintf("%s\033[1;7m  %s  \033[0m", theme.Accent, label))
		} else {
			tabStrs = append(tabStrs, fmt.Sprintf("\033[90m[ \033[37m%s\033[90m ]\033[0m", label))
		}
	}

	tabSep := "  "
	if w < 75 {
		tabSep = " "
	}
	tabsLine := "  " + strings.Join(tabStrs, tabSep)
	if visualLen(tabsLine) >= w {
		tabsLine = truncateAnsi(tabsLine, w-1)
	}

	if ld.termHeight >= 28 {
		rows = append(rows, "")
		rows = append(rows, tabsLine)
		rows = append(rows, "")
	} else if ld.termHeight >= 22 {
		rows = append(rows, tabsLine)
		rows = append(rows, "")
	} else {
		rows = append(rows, tabsLine)
	}

	return rows
}

func (ld *LiveDisplay) getFooterRows(theme Theme, withLeadingBlank bool) []string {
	var rows []string
	w := ld.termWidth

	keyQ := fmt.Sprintf("%s\033[1;7m Q \033[0m", theme.Accent)
	keyTab := fmt.Sprintf("%s\033[1;7m Tab \033[0m", theme.Accent)
	key1 := fmt.Sprintf("%s\033[1;7m 1-6 \033[0m", theme.Accent)

	refreshRate := "350ms"
	if ld.isFast {
		refreshRate = "200ms"
	}

	var leftPart, rightPart string
	if ld.tab == "logs" {
		filterLabel := ld.logFilter
		if filterLabel == "" {
			filterLabel = "ALL"
		}
		keyF := fmt.Sprintf("%s\033[1;7m F \033[0m", theme.Accent)
		keyScroll := fmt.Sprintf("%s\033[1;7m ↑/↓ \033[0m", theme.Accent)
		if w >= 95 {
			leftPart = fmt.Sprintf(" %s Quit   %s Filter (%s)   %s Scroll (j/k)   %s Direct Tab", keyQ, keyF, filterLabel, keyScroll, key1)
			rightPart = fmt.Sprintf("\033[90mRefresh: %s │ KernelView \033[0m", refreshRate)
		} else if w >= 70 {
			leftPart = fmt.Sprintf(" %s Quit  %s Filter (%s)  %s Scroll  %s Direct", keyQ, keyF, filterLabel, keyScroll, key1)
			rightPart = "\033[90mKernelView \033[0m"
		} else {
			leftPart = fmt.Sprintf(" %s Quit  %s Filter (%s)", keyQ, keyF, filterLabel)
			rightPart = ""
		}
	} else if w >= 95 {
		leftPart = fmt.Sprintf(" %s Quit   %s Next Tab (or ←/→/h/l)   %s Direct Tab", keyQ, keyTab, key1)
		rightPart = fmt.Sprintf("\033[90mRefresh: %s │ KernelView \033[0m", refreshRate)
	} else if w >= 70 {
		leftPart = fmt.Sprintf(" %s Quit  %s Tab (←/→)  %s Direct", keyQ, keyTab, key1)
		rightPart = "\033[90mKernelView \033[0m"
	} else {
		leftPart = fmt.Sprintf(" %s Quit  %s Tab", keyQ, keyTab)
		rightPart = ""
	}

	leftLen := visualLen(leftPart)
	rightLen := visualLen(rightPart)
	fillLen := w - leftLen - rightLen - 1
	if fillLen < 1 {
		fillLen = 1
	}

	footerText := fmt.Sprintf("%s%s%s", leftPart, strings.Repeat(" ", fillLen), rightPart)
	if visualLen(footerText) >= w {
		footerText = truncateAnsi(footerText, w-1)
	}

	if withLeadingBlank {
		rows = append(rows, "")
	}
	rows = append(rows, footerText)
	return rows
}

// -------------------------------------------------------------
// Tab 1: Dashboard
// -------------------------------------------------------------

func (ld *LiveDisplay) renderDashboard(metrics *gather.LiveMetrics, theme Theme, availableHeight int) []string {
	isDualCol := ld.termWidth >= 80 && availableHeight >= 14

	if !isDualCol {
		return ld.renderDashboardSingleCol(metrics, theme, availableHeight)
	}

	// Dual Column Mode
	leftW := (ld.termWidth - 3) / 2
	rightW := ld.termWidth - leftW - 3

	gpus := splitGPUs(ld.static.GPU)

	// --- Left Column: Box 1 (System & Hardware) + Box 2 (Network Info) ---
	sysBoxH := (availableHeight * 11) / 20
	if len(gpus) > 1 && availableHeight-(sysBoxH+len(gpus)-1) >= 8 {
		sysBoxH += len(gpus) - 1
	}
	if sysBoxH < 8 {
		sysBoxH = 8
	}
	netBoxH := availableHeight - sysBoxH

	wmDe := ld.static.WindowManager
	if ld.static.DE != "" {
		if wmDe != "" && wmDe != ld.static.DE {
			wmDe = fmt.Sprintf("%s (%s)", wmDe, ld.static.DE)
		} else {
			wmDe = ld.static.DE
		}
	}
	if wmDe == "" {
		wmDe = "N/A"
	}

	sysLines := []string{
		formatKeyVal("OS", ld.static.OS, leftW-4, theme),
		formatKeyVal("Host", ld.static.Host, leftW-4, theme),
		formatKeyVal("Kernel", ld.static.Kernel, leftW-4, theme),
		formatKeyVal("Uptime", metrics.Uptime, leftW-4, theme),
		formatKeyVal("CPU", ld.static.CPU, leftW-4, theme),
	}
	for _, gpu := range gpus {
		sysLines = append(sysLines, formatKeyVal("GPU", gpu, leftW-4, theme))
	}
	sysLines = append(sysLines,
		formatKeyVal("Memory", ld.static.RAM, leftW-4, theme),
		formatKeyVal("DE / WM", wmDe, leftW-4, theme),
		formatKeyVal("Resolution", func() string {
			if ld.static.Resolution == "" || ld.static.Resolution == "Unknown" {
				return "N/A"
			}
			return ld.static.Resolution
		}(), leftW-4, theme),
		formatKeyVal("Shell / Term", fmt.Sprintf("%s / %s", ld.static.Shell, ld.static.Terminal), leftW-4, theme),
		formatKeyVal("Packages", ld.static.Packages, leftW-4, theme),
		formatKeyVal("Local IP", ld.static.IPAddress, leftW-4, theme),
		formatKeyVal("Virt / Locale", fmt.Sprintf("%s / %s", ld.static.Virtualization, ld.static.Locale), leftW-4, theme),
	)
	sysBox := drawBox("◆ System & Hardware", sysLines, leftW, sysBoxH, theme)

	// Clean Network Information Box
	var netLines []string
	netLines = append(netLines, formatKeyVal("Active Interface", metrics.NetIface, leftW-4, theme))
	netLines = append(netLines, formatKeyVal("Local IP Address", ld.static.IPAddress, leftW-4, theme))
	netLines = append(netLines, formatKeyVal("Download Speed", fmt.Sprintf("▼ %s/s (Peak: %s/s)", gather.FormatBytes(uint64(metrics.NetRxSpeed)), gather.FormatBytes(uint64(ld.peakRx))), leftW-4, theme))
	netLines = append(netLines, formatKeyVal("Upload Speed", fmt.Sprintf("▲ %s/s (Peak: %s/s)", gather.FormatBytes(uint64(metrics.NetTxSpeed)), gather.FormatBytes(uint64(ld.peakTx))), leftW-4, theme))
	netLines = append(netLines, formatKeyVal("Total Download", fmt.Sprintf("▼ %s", gather.FormatBytes(metrics.NetRxTotal)), leftW-4, theme))
	netLines = append(netLines, formatKeyVal("Total Upload", fmt.Sprintf("▲ %s", gather.FormatBytes(metrics.NetTxTotal)), leftW-4, theme))

	netBox := drawBox("▲ Network Activity & IO", netLines, leftW, netBoxH, theme)

	leftCol := append(sysBox, netBox...)

	// --- Right Column: Box 3 (Resource Monitor) + Box 4 (Top Processes) ---
	resBoxH := 8
	if metrics.GPUMetrics.HasGPU {
		resBoxH = 9
		if metrics.GPUMetrics.HasDedicatedVRAM && metrics.GPUMetrics.GPUMemTotal > 0 {
			resBoxH++
		}
	}
	if metrics.SwapTotal > 0 {
		resBoxH++
	}
	procBoxH := availableHeight - resBoxH

	// Resource Monitor Lines with Clean Progress Bars
	barW := rightW - 28
	if barW > 26 {
		barW = 26
	}
	if barW < 10 {
		barW = 10
	}

	var resLines []string
	cpuTempStr := "N/A"
	if metrics.Temperature > 0 {
		cpuTempStr = formatTemp(metrics.Temperature)
	}

	resLines = append(resLines, fmt.Sprintf("%-10s %s  %s",
		fmt.Sprintf("%sCPU Usage%s\033[90m:%s", theme.Key, theme.Reset, theme.Reset),
		drawCleanBar(metrics.CPUUsage, barW),
		cpuTempStr))

	resLines = append(resLines, fmt.Sprintf("%-10s %s  \033[38;5;244m%s / %s\033[0m",
		fmt.Sprintf("%sRAM Usage%s\033[90m:%s", theme.Key, theme.Reset, theme.Reset),
		drawCleanBar(metrics.RAMPercent, barW),
		gather.FormatBytes(metrics.RAMUsed), gather.FormatBytes(metrics.RAMTotal)))

	if metrics.SwapTotal > 0 {
		resLines = append(resLines, fmt.Sprintf("%-10s %s  \033[38;5;244m%s / %s\033[0m",
			fmt.Sprintf("%sSwap     %s\033[90m:%s", theme.Key, theme.Reset, theme.Reset),
			drawCleanBar(metrics.SwapPercent, barW),
			gather.FormatBytes(metrics.SwapUsed), gather.FormatBytes(metrics.SwapTotal)))
	}

	resLines = append(resLines, fmt.Sprintf("%-10s %s  \033[38;5;244m%s / %s\033[0m",
		fmt.Sprintf("%sDisk (/) %s\033[90m:%s", theme.Key, theme.Reset, theme.Reset),
		drawCleanBar(metrics.DiskPercent, barW),
		gather.FormatBytes(metrics.DiskUsed), gather.FormatBytes(metrics.DiskTotal)))

	if metrics.GPUMetrics.HasGPU {
		gpuTempStr := "N/A"
		if metrics.GPUMetrics.GPUTemp > 0 {
			gpuTempStr = formatTemp(metrics.GPUMetrics.GPUTemp)
		}
		resLines = append(resLines, fmt.Sprintf("%-10s %s  %s",
			fmt.Sprintf("%sGPU Usage%s\033[90m:%s", theme.Key, theme.Reset, theme.Reset),
			drawCleanBar(metrics.GPUMetrics.GPUUsage, barW),
			gpuTempStr))
		if metrics.GPUMetrics.HasDedicatedVRAM && metrics.GPUMetrics.GPUMemTotal > 0 {
			resLines = append(resLines, fmt.Sprintf("%-10s %s  \033[38;5;244m%s / %s\033[0m",
				fmt.Sprintf("%sVRAM     %s\033[90m:%s", theme.Key, theme.Reset, theme.Reset),
				drawCleanBar(metrics.GPUMetrics.GPUMemUsage, barW),
				gather.FormatBytes(metrics.GPUMetrics.GPUMemUsed*1024*1024),
				gather.FormatBytes(metrics.GPUMetrics.GPUMemTotal*1024*1024)))
		}
	}

	resBox := drawBox("◈ Resource Monitor", resLines, rightW, resBoxH, theme)

	// Top Processes Lines
	var procLines []string
	nameW := rightW - 28
	if nameW < 8 {
		nameW = 8
	}

	procLines = append(procLines, fmt.Sprintf("%s%-6s %-*s %7s %7s%s", theme.Key, "PID", nameW, "COMMAND", "CPU%", "RAM", theme.Reset))
	procLines = append(procLines, "\033[90m"+strings.Repeat("─", rightW-4)+theme.Reset)

	maxProcs := procBoxH - 4
	if maxProcs < 1 {
		maxProcs = 1
	}

	actualCount := len(metrics.Processes)
	if actualCount > maxProcs {
		actualCount = maxProcs
	}

	for i := 0; i < actualCount; i++ {
		p := metrics.Processes[i]
		cpuColor := "\033[38;5;250m"
		if p.CPU >= 50.0 {
			cpuColor = "\033[1;38;5;196m" // Bold Red
		} else if p.CPU >= 15.0 {
			cpuColor = "\033[1;38;5;220m" // Amber
		} else if p.CPU >= 5.0 {
			cpuColor = "\033[38;5;48m" // Green
		}

		ramStr := formatShortBytes(p.RAM)
		row := fmt.Sprintf("\033[38;5;45m%-6d\033[0m %-*s %s%6.1f%%\033[0m %7s",
			p.PID, nameW, truncateAnsi(p.Name, nameW), cpuColor, p.CPU, ramStr)
		procLines = append(procLines, row)
	}

	procBox := drawBox("⬢ Top Processes", procLines, rightW, procBoxH, theme)

	rightCol := append(resBox, procBox...)

	return printSideBySide(leftCol, rightCol, 2)
}

func (ld *LiveDisplay) renderDashboardSingleCol(metrics *gather.LiveMetrics, theme Theme, availableHeight int) []string {
	w := ld.termWidth - 2
	if w < 40 {
		w = 40
	}

	var allRows []string

	// 1. Resource Monitor
	barW := 16
	var resLines []string
	resLines = append(resLines, fmt.Sprintf("%-10s %s", "CPU Usage:", drawCleanBar(metrics.CPUUsage, barW)))
	resLines = append(resLines, fmt.Sprintf("%-10s %s", "RAM Usage:", drawCleanBar(metrics.RAMPercent, barW)))
	resLines = append(resLines, formatKeyVal("RAM Bytes", fmt.Sprintf("%s / %s", gather.FormatBytes(metrics.RAMUsed), gather.FormatBytes(metrics.RAMTotal)), w-4, theme))
	resLines = append(resLines, fmt.Sprintf("%-10s %s", "Disk (/):", drawCleanBar(metrics.DiskPercent, barW)))
	if metrics.GPUMetrics.HasGPU {
		resLines = append(resLines, fmt.Sprintf("%-10s %s", "GPU Usage:", drawCleanBar(metrics.GPUMetrics.GPUUsage, barW)))
		if metrics.GPUMetrics.HasDedicatedVRAM && metrics.GPUMetrics.GPUMemTotal > 0 {
			resLines = append(resLines, fmt.Sprintf("%-10s %s %s / %s",
				"VRAM:",
				drawCleanBar(metrics.GPUMetrics.GPUMemUsage, barW),
				gather.FormatBytes(metrics.GPUMetrics.GPUMemUsed*1024*1024),
				gather.FormatBytes(metrics.GPUMetrics.GPUMemTotal*1024*1024)))
		}
	}

	resH := len(resLines) + 2
	resBox := drawBox("◈ Resource Monitor", resLines, w, resH, theme)
	allRows = append(allRows, resBox...)

	// 2. Processes
	remH := availableHeight - len(allRows)
	if remH >= 6 {
		nameW := w - 24
		if nameW < 8 {
			nameW = 8
		}
		var procLines []string
		procLines = append(procLines, fmt.Sprintf("%s%-6s %-*s %6s %7s%s", theme.Key, "PID", nameW, "COMMAND", "CPU%", "RAM", theme.Reset))
		procLines = append(procLines, "\033[90m"+strings.Repeat("─", w-4)+theme.Reset)

		maxProcs := remH - 4
		if maxProcs > len(metrics.Processes) {
			maxProcs = len(metrics.Processes)
		}
		for i := 0; i < maxProcs; i++ {
			p := metrics.Processes[i]
			cpuColor := "\033[38;5;250m"
			if p.CPU >= 20.0 {
				cpuColor = "\033[1;38;5;196m"
			} else if p.CPU >= 5.0 {
				cpuColor = "\033[1;38;5;220m"
			}
			row := fmt.Sprintf("\033[38;5;45m%-6d\033[0m %-*s %s%5.1f%%\033[0m %7s",
				p.PID, nameW, truncateAnsi(p.Name, nameW), cpuColor, p.CPU, formatShortBytes(p.RAM))
			procLines = append(procLines, row)
		}
		procBox := drawBox("⬢ Top Processes", procLines, w, remH, theme)
		allRows = append(allRows, procBox...)
	}

	return allRows
}

// -------------------------------------------------------------
// Tab 2: Processes (Full Height & Full Width Table)
// -------------------------------------------------------------

func (ld *LiveDisplay) renderProcesses(metrics *gather.LiveMetrics, theme Theme, availableHeight int) []string {
	w := ld.termWidth - 2
	if w < 50 {
		w = 50
	}

	pidW := 8
	userW := 10
	cpuW := 16
	ramPercW := 16
	ramByteW := 10
	nameW := w - pidW - userW - cpuW - ramPercW - ramByteW - 8
	if nameW < 12 {
		nameW = 12
	}

	var procLines []string
	header := fmt.Sprintf("%s%-*s %-*s %-*s %*s %*s %*s%s",
		theme.Key, pidW, "PID", userW, "USER", nameW, "COMMAND / PROCESS", cpuW, "CPU USAGE", ramPercW, "MEM USAGE", ramByteW, "RAM", theme.Reset)
	procLines = append(procLines, header)
	procLines = append(procLines, "\033[90m"+strings.Repeat("─", w-4)+theme.Reset)

	maxRows := availableHeight - 4
	if maxRows < 1 {
		maxRows = 1
	}

	totalProcs := len(metrics.Processes)
	count := totalProcs
	if count > maxRows {
		count = maxRows
	}

	for i := 0; i < count; i++ {
		p := metrics.Processes[i]
		cpuBar := drawMiniBar(p.CPU, 6)
		ramBar := drawMiniBar(float64(p.RAMPerc), 6)

		userStr := "root"
		if p.PID > 100 {
			userStr = ld.static.Host
			if len(userStr) > userW {
				userStr = userStr[:userW]
			}
		}

		cpuText := fmt.Sprintf("%5.1f%% %s", p.CPU, cpuBar)
		ramText := fmt.Sprintf("%5.1f%% %s", p.RAMPerc, ramBar)

		row := fmt.Sprintf("\033[38;5;45m%-*d\033[0m \033[38;5;244m%-*s\033[0m %-*s %*s %*s \033[38;5;250m%*s\033[0m",
			pidW, p.PID,
			userW, userStr,
			nameW, truncateAnsi(p.Name, nameW),
			cpuW, cpuText,
			ramPercW, ramText,
			ramByteW, formatShortBytes(p.RAM))
		procLines = append(procLines, row)
	}

	box := drawBox(fmt.Sprintf("⬢ Process Activity Monitor (%d total processes)", totalProcs), procLines, w, availableHeight, theme)
	return box
}

// -------------------------------------------------------------
// Tab 3: Network (Clean Summary & Interfaces Table)
// -------------------------------------------------------------

func (ld *LiveDisplay) renderNetwork(metrics *gather.LiveMetrics, theme Theme, availableHeight int) []string {
	w := ld.termWidth - 2
	if w < 50 {
		w = 50
	}

	var netLines []string

	// 1. Network Metadata Header Cards
	netLines = append(netLines, formatKeyVal("Hostname", ld.static.Hostname, w-4, theme))
	netLines = append(netLines, formatKeyVal("Active Interface", fmt.Sprintf("%s (IP: %s)", metrics.NetIface, ld.static.IPAddress), w-4, theme))
	netLines = append(netLines, formatKeyVal("Download Speed", fmt.Sprintf("▼ %s/s (Peak: %s/s)", gather.FormatBytes(uint64(metrics.NetRxSpeed)), gather.FormatBytes(uint64(ld.peakRx))), w-4, theme))
	netLines = append(netLines, formatKeyVal("Upload Speed", fmt.Sprintf("▲ %s/s (Peak: %s/s)", gather.FormatBytes(uint64(metrics.NetTxSpeed)), gather.FormatBytes(uint64(ld.peakTx))), w-4, theme))
	netLines = append(netLines, formatKeyVal("Total Traffic", fmt.Sprintf("▼ Download: %s   ▲ Upload: %s", gather.FormatBytes(metrics.NetRxTotal), gather.FormatBytes(metrics.NetTxTotal)), w-4, theme))
	netLines = append(netLines, "")

	// 2. Network Interfaces Table
	ifaceColW := 18
	speedColW := 14
	netLines = append(netLines, fmt.Sprintf("%s%-*s %-*s %*s %*s%s", theme.Key, ifaceColW, "INTERFACE", 12, "STATE", speedColW, "RX SPEED", speedColW, "TX SPEED", theme.Reset))
	netLines = append(netLines, "\033[90m"+strings.Repeat("─", w-4)+theme.Reset)

	ifaces, err := net.Interfaces()
	if err == nil {
		for _, iface := range ifaces {
			if iface.Flags&net.FlagUp == 0 && iface.Flags&net.FlagLoopback == 0 {
				continue
			}
			stateStr := "\033[38;5;48mUP\033[0m"
			if iface.Flags&net.FlagUp == 0 {
				stateStr = "\033[38;5;196mDOWN\033[0m"
			}
			name := iface.Name
			if iface.Flags&net.FlagLoopback != 0 {
				name += " (lo)"
			}

			var rxS, txS string
			if iface.Name == metrics.NetIface {
				rxS = fmt.Sprintf("%s/s", gather.FormatBytes(uint64(metrics.NetRxSpeed)))
				txS = fmt.Sprintf("%s/s", gather.FormatBytes(uint64(metrics.NetTxSpeed)))
			} else {
				rxS = "0 B/s"
				txS = "0 B/s"
			}

			row := fmt.Sprintf("%-*s %-*s %*s %*s", ifaceColW, name, 12+9, stateStr, speedColW, rxS, speedColW, txS)
			netLines = append(netLines, row)
		}
	}

	box := drawBox("▲ Network Interfaces & Bandwidth Monitor", netLines, w, availableHeight, theme)
	return box
}

// -------------------------------------------------------------
// Tab 4: CPU Cores (Per-Core Thread Grid & Telemetry)
// -------------------------------------------------------------

func (ld *LiveDisplay) renderCores(metrics *gather.LiveMetrics, theme Theme, availableHeight int) []string {
	w := ld.termWidth - 2
	if w < 50 {
		w = 50
	}

	var coreLines []string

	// 1. CPU Hardware Info
	coreLines = append(coreLines, formatKeyVal("CPU Model", ld.static.CPU, w-4, theme))
	metaInfo := fmt.Sprintf("Threads: %d  │  Base Clock: %s  │  Temperature: %s",
		len(metrics.CPUCores), ld.static.CPUSpeed, formatTemp(metrics.Temperature))
	coreLines = append(coreLines, formatKeyVal("Topology", metaInfo, w-4, theme))
	coreLines = append(coreLines, fmt.Sprintf("%-16s %s",
		fmt.Sprintf("%sOverall CPU Load%s\033[90m:%s", theme.Key, theme.Reset, theme.Reset),
		drawCleanBar(metrics.CPUUsage, 24)))
	coreLines = append(coreLines, "")

	// 2. Grid for CPU Cores (2 or 4 Columns)
	numCores := len(metrics.CPUCores)
	if numCores > 0 {
		numCols := 2
		if w >= 110 && numCores >= 8 {
			numCols = 4
		}

		colW := (w - 4 - (numCols-1)*3) / numCols
		if colW < 20 {
			colW = 20
			numCols = 2
		}

		barW := colW - 18
		if barW < 8 {
			barW = 8
		}
		if barW > 24 {
			barW = 24
		}

		for i := 0; i < numCores; i += numCols {
			var colParts []string
			for c := 0; c < numCols; c++ {
				idx := i + c
				if idx < numCores {
					val := metrics.CPUCores[idx]
					bar := drawCleanBar(val, barW)
					part := fmt.Sprintf("%sCPU %-2d%s\033[90m:%s %s", theme.Key, idx, theme.Reset, theme.Reset, bar)
					colParts = append(colParts, part)
				} else {
					colParts = append(colParts, strings.Repeat(" ", colW))
				}
			}
			coreLines = append(coreLines, strings.Join(colParts, " \033[90m│\033[0m "))
		}
	} else {
		coreLines = append(coreLines, "No per-core CPU telemetry available.")
	}

	box := drawBox("■ CPU Cores Telemetry & Frequency", coreLines, w, availableHeight, theme)
	return box
}

// -------------------------------------------------------------
// Tab 5: Disk / IO (Storage Pools & Real-Time I/O Telemetry)
// -------------------------------------------------------------

func (ld *LiveDisplay) renderDisk(metrics *gather.LiveMetrics, theme Theme, availableHeight int) []string {
	w := ld.termWidth - 2
	if w < 50 {
		w = 50
	}

	if availableHeight >= 16 {
		return ld.renderDiskTwoBoxes(metrics, theme, w, availableHeight)
	}
	return ld.renderDiskCompact(metrics, theme, w, availableHeight)
}

func (ld *LiveDisplay) renderDiskTwoBoxes(metrics *gather.LiveMetrics, theme Theme, w int, availableHeight int) []string {
	partCount := len(metrics.DiskPartitions)
	if partCount == 0 {
		partCount = 1
	}

	box1H := partCount + 4
	maxBox1H := availableHeight / 2
	if box1H > maxBox1H {
		box1H = maxBox1H
	}
	if box1H < 6 {
		box1H = 6
	}
	box2H := availableHeight - box1H

	// --- Box 1: Mounted Filesystems & Storage Pools ---
	var mountLines []string

	mountW := 12
	devW := 14
	fsW := 7
	totalW := 9
	usedW := 9
	freeW := 9

	if w >= 95 {
		mountW = 14
		devW = 16
		fsW = 8
		totalW = 10
		usedW = 10
		freeW = 10
	}

	contentW := w - 4
	remW := contentW - (mountW + devW + fsW + totalW + usedW + freeW + 6)
	barColW := remW
	if barColW < 14 {
		barColW = 14
		if devW > 12 {
			devW = 12
		}
	}

	header1 := padLine(fmt.Sprintf("%sMOUNT%s", theme.Key, theme.Reset), mountW) + " " +
		padLine(fmt.Sprintf("%sDEVICE%s", theme.Key, theme.Reset), devW) + " " +
		padLine(fmt.Sprintf("%sTYPE%s", theme.Key, theme.Reset), fsW) + " " +
		padLeft(fmt.Sprintf("%sTOTAL%s", theme.Key, theme.Reset), totalW) + " " +
		padLeft(fmt.Sprintf("%sUSED%s", theme.Key, theme.Reset), usedW) + " " +
		padLeft(fmt.Sprintf("%sFREE%s", theme.Key, theme.Reset), freeW) + " " +
		padLeft(fmt.Sprintf("%sCAPACITY%s", theme.Key, theme.Reset), barColW)
	mountLines = append(mountLines, header1)
	mountLines = append(mountLines, "\033[90m"+strings.Repeat("─", contentW)+theme.Reset)

	maxParts := box1H - 4
	if maxParts < 1 {
		maxParts = 1
	}
	visibleParts := len(metrics.DiskPartitions)
	if visibleParts > maxParts {
		visibleParts = maxParts
	}

	for i := 0; i < visibleParts; i++ {
		p := metrics.DiskPartitions[i]
		cleanBarW := barColW - 8
		if cleanBarW < 4 {
			cleanBarW = 4
		}
		if cleanBarW > 18 {
			cleanBarW = 18
		}
		barStr := drawCleanBar(p.UsedPercent, cleanBarW)

		mountStr := fmt.Sprintf("\033[38;5;45m%s\033[0m", truncateAnsi(p.Mountpoint, mountW))
		devStr := fmt.Sprintf("\033[38;5;244m%s\033[0m", truncateAnsi(p.Device, devW))
		fsStr := p.Fstype

		row := padLine(mountStr, mountW) + " " +
			padLine(devStr, devW) + " " +
			padLine(fsStr, fsW) + " " +
			padLeft(gather.FormatBytes(p.Total), totalW) + " " +
			padLeft(gather.FormatBytes(p.Used), usedW) + " " +
			padLeft(gather.FormatBytes(p.Free), freeW) + " " +
			padLeft(barStr, barColW)
		mountLines = append(mountLines, row)
	}

	if len(metrics.DiskPartitions) == 0 {
		mountLines = append(mountLines, "No mounted partitions found.")
	}

	box1 := drawBox("◆ Storage Volumes & Mounted Filesystems", mountLines, w, box1H, theme)

	// --- Box 2: Block Devices & Real-Time I/O Activity ---
	var devLines []string

	devLines = append(devLines, formatKeyVal("Read Speed", fmt.Sprintf("▼ %s/s (Peak: %s/s)", gather.FormatBytes(uint64(metrics.DiskReadSpeed)), gather.FormatBytes(uint64(ld.peakDiskRead))), contentW, theme))
	devLines = append(devLines, formatKeyVal("Write Speed", fmt.Sprintf("▲ %s/s (Peak: %s/s)", gather.FormatBytes(uint64(metrics.DiskWriteSpeed)), gather.FormatBytes(uint64(ld.peakDiskWrite))), contentW, theme))
	devLines = append(devLines, formatKeyVal("Total Transferred", fmt.Sprintf("▼ Read: %s   ▲ Write: %s", gather.FormatBytes(metrics.DiskReadTotal), gather.FormatBytes(metrics.DiskWriteTotal)), contentW, theme))
	if box2H >= 12 {
		devLines = append(devLines, formatKeyVal("Root Usage (/)", fmt.Sprintf("%s / %s (%s)", gather.FormatBytes(metrics.DiskUsed), gather.FormatBytes(metrics.DiskTotal), drawCleanBar(metrics.DiskPercent, 18)), contentW, theme))
	}
	devLines = append(devLines, "")

	dNameW := 12
	dStateW := 10
	dSpeedW := 14
	dIopsW := 11
	dTotalW := 12

	if w < 90 {
		dNameW = 10
		dStateW = 8
		dSpeedW = 12
		dIopsW = 9
		dTotalW = 11
	}

	showTotals := w >= 80

	var headerParts []string
	headerParts = append(headerParts, padLine(fmt.Sprintf("%sDEVICE%s", theme.Key, theme.Reset), dNameW))
	headerParts = append(headerParts, padLine(fmt.Sprintf("%sSTATE%s", theme.Key, theme.Reset), dStateW))
	headerParts = append(headerParts, padLeft(fmt.Sprintf("%sREAD / SEC%s", theme.Key, theme.Reset), dSpeedW))
	headerParts = append(headerParts, padLeft(fmt.Sprintf("%sWRITE / SEC%s", theme.Key, theme.Reset), dSpeedW))
	headerParts = append(headerParts, padLeft(fmt.Sprintf("%sR-IOPS%s", theme.Key, theme.Reset), dIopsW))
	headerParts = append(headerParts, padLeft(fmt.Sprintf("%sW-IOPS%s", theme.Key, theme.Reset), dIopsW))
	if showTotals {
		headerParts = append(headerParts, padLeft(fmt.Sprintf("%sTOTAL READ%s", theme.Key, theme.Reset), dTotalW))
		headerParts = append(headerParts, padLeft(fmt.Sprintf("%sTOTAL WRITE%s", theme.Key, theme.Reset), dTotalW))
	}
	devLines = append(devLines, strings.Join(headerParts, " "))
	devLines = append(devLines, "\033[90m"+strings.Repeat("─", contentW)+theme.Reset)

	maxDevs := box2H - len(devLines) - 3
	if maxDevs < 1 {
		maxDevs = 1
	}
	devCount := len(metrics.DiskDevices)
	if devCount > maxDevs {
		devCount = maxDevs
	}

	for i := 0; i < devCount; i++ {
		d := metrics.DiskDevices[i]
		isActive := d.ReadSpeed > 0 || d.WriteSpeed > 0

		stateStr := "\033[90mIDLE\033[0m"
		if isActive {
			stateStr = "\033[38;5;48mACTIVE\033[0m"
		}

		var rSpeedStr, wSpeedStr string
		if d.ReadSpeed > 0 {
			rSpeedStr = fmt.Sprintf("\033[38;5;48m▼ %s/s\033[0m", gather.FormatBytes(uint64(d.ReadSpeed)))
		} else {
			rSpeedStr = "\033[90m0 B/s\033[0m"
		}

		if d.WriteSpeed > 0 {
			wSpeedStr = fmt.Sprintf("\033[38;5;220m▲ %s/s\033[0m", gather.FormatBytes(uint64(d.WriteSpeed)))
		} else {
			wSpeedStr = "\033[90m0 B/s\033[0m"
		}

		var rIopsStr, wIopsStr string
		if d.ReadIOPS > 0 {
			rIopsStr = fmt.Sprintf("\033[38;5;48m%.0f/s\033[0m", d.ReadIOPS)
		} else {
			rIopsStr = "\033[90m0/s\033[0m"
		}

		if d.WriteIOPS > 0 {
			wIopsStr = fmt.Sprintf("\033[38;5;220m%.0f/s\033[0m", d.WriteIOPS)
		} else {
			wIopsStr = "\033[90m0/s\033[0m"
		}

		nameStr := fmt.Sprintf("\033[38;5;45m%s\033[0m", truncateAnsi(d.Name, dNameW))

		var rowParts []string
		rowParts = append(rowParts, padLine(nameStr, dNameW))
		rowParts = append(rowParts, padLine(stateStr, dStateW))
		rowParts = append(rowParts, padLeft(rSpeedStr, dSpeedW))
		rowParts = append(rowParts, padLeft(wSpeedStr, dSpeedW))
		rowParts = append(rowParts, padLeft(rIopsStr, dIopsW))
		rowParts = append(rowParts, padLeft(wIopsStr, dIopsW))
		if showTotals {
			rowParts = append(rowParts, padLeft(gather.FormatBytes(d.ReadTotal), dTotalW))
			rowParts = append(rowParts, padLeft(gather.FormatBytes(d.WriteTotal), dTotalW))
		}
		devLines = append(devLines, strings.Join(rowParts, " "))
	}

	if len(metrics.DiskDevices) == 0 {
		devLines = append(devLines, "No block device I/O counters available.")
	}

	box2 := drawBox("▲ Block Devices & Real-Time I/O Activity", devLines, w, box2H, theme)

	return append(box1, box2...)
}

func (ld *LiveDisplay) renderDiskCompact(metrics *gather.LiveMetrics, theme Theme, w int, availableHeight int) []string {
	contentW := w - 4
	var lines []string

	lines = append(lines, formatKeyVal("Overall Read", fmt.Sprintf("▼ %s/s (Peak: %s/s)", gather.FormatBytes(uint64(metrics.DiskReadSpeed)), gather.FormatBytes(uint64(ld.peakDiskRead))), contentW, theme))
	lines = append(lines, formatKeyVal("Overall Write", fmt.Sprintf("▲ %s/s (Peak: %s/s)", gather.FormatBytes(uint64(metrics.DiskWriteSpeed)), gather.FormatBytes(uint64(ld.peakDiskWrite))), contentW, theme))
	lines = append(lines, formatKeyVal("Root Usage (/)", fmt.Sprintf("%s / %s (%s)", gather.FormatBytes(metrics.DiskUsed), gather.FormatBytes(metrics.DiskTotal), drawCleanBar(metrics.DiskPercent, 14)), contentW, theme))
	lines = append(lines, "")

	mountW := 12
	totalW := 10
	usedW := 10
	barW := contentW - (mountW + totalW + usedW + 3)
	if barW < 12 {
		barW = 12
	}

	lines = append(lines, padLine(fmt.Sprintf("%sMOUNT%s", theme.Key, theme.Reset), mountW)+" "+
		padLeft(fmt.Sprintf("%sTOTAL%s", theme.Key, theme.Reset), totalW)+" "+
		padLeft(fmt.Sprintf("%sUSED%s", theme.Key, theme.Reset), usedW)+" "+
		padLeft(fmt.Sprintf("%sCAPACITY%s", theme.Key, theme.Reset), barW))
	lines = append(lines, "\033[90m"+strings.Repeat("─", contentW)+theme.Reset)

	maxRows := availableHeight - len(lines) - 3
	if maxRows < 1 {
		maxRows = 1
	}
	count := len(metrics.DiskPartitions)
	if count > maxRows {
		count = maxRows
	}

	for i := 0; i < count; i++ {
		p := metrics.DiskPartitions[i]
		barStr := drawCleanBar(p.UsedPercent, 8)
		row := padLine(fmt.Sprintf("\033[38;5;45m%s\033[0m", truncateAnsi(p.Mountpoint, mountW)), mountW) + " " +
			padLeft(gather.FormatBytes(p.Total), totalW) + " " +
			padLeft(gather.FormatBytes(p.Used), usedW) + " " +
			padLeft(barStr, barW)
		lines = append(lines, row)
	}

	box := drawBox("◆ Disk Storage & Real-Time I/O Telemetry", lines, w, availableHeight, theme)
	return box
}

// -------------------------------------------------------------
// Tab 6: Logs (System Logs & Journal Stream)
// -------------------------------------------------------------

func (ld *LiveDisplay) renderLogs(metrics *gather.LiveMetrics, theme Theme, availableHeight int) []string {
	w := ld.termWidth - 2
	if w < 50 {
		w = 50
	}

	timeW := 8
	if w >= 110 {
		timeW = 15
	}
	levelW := 6
	srcW := 18
	if w < 90 {
		srcW = 15
	}
	contentW := w - 4
	if contentW < 40 {
		contentW = 40
	}
	msgW := contentW - timeW - levelW - srcW - 3
	if msgW < 12 {
		msgW = 12
	}

	var logLines []string

	header := fmt.Sprintf("%s%-*s %-*s %-*s %-*s%s",
		theme.Key, timeW, "TIME", levelW, "LEVEL", srcW, "SOURCE / DAEMON", msgW, "LOG MESSAGE", theme.Reset)
	logLines = append(logLines, header)
	logLines = append(logLines, "\033[90m"+strings.Repeat("─", w-4)+theme.Reset)

	maxRows := availableHeight - 4
	if maxRows < 1 {
		maxRows = 1
	}

	logs := metrics.Logs
	totalLogs := len(logs)

	if totalLogs == 0 {
		logLines = append(logLines, "")
		logLines = append(logLines, "  \033[90mCollecting system logs or journal unavailable...\033[0m")
		logLines = append(logLines, "  \033[38;5;244mTip: Run with elevated permissions (or add user to systemd-journal group) to stream full logs.\033[0m")
	} else {
		// 1. Calculate severity statistics
		var infoCount, warnCount, errCount, debugCount int
		for _, l := range logs {
			switch l.Level {
			case "ERR":
				errCount++
			case "WARN":
				warnCount++
			case "DEBUG":
				debugCount++
			default:
				infoCount++
			}
		}

		// 2. Apply active filter
		var filteredLogs []gather.SystemLogEntry
		for _, l := range logs {
			switch ld.logFilter {
			case "ERR":
				if l.Level == "ERR" {
					filteredLogs = append(filteredLogs, l)
				}
			case "WARN+ERR":
				if l.Level == "ERR" || l.Level == "WARN" {
					filteredLogs = append(filteredLogs, l)
				}
			case "INFO":
				if l.Level == "INFO" {
					filteredLogs = append(filteredLogs, l)
				}
			default:
				filteredLogs = append(filteredLogs, l)
			}
		}

		totalFiltered := len(filteredLogs)
		if totalFiltered == 0 {
			logLines = append(logLines, "")
			logLines = append(logLines, fmt.Sprintf("  \033[90mNo logs matching filter [%s]. Press 'f' to change filter.\033[0m", ld.logFilter))
		} else {
			// 3. Apply scroll offset
			maxOffset := totalFiltered - maxRows
			if maxOffset < 0 {
				maxOffset = 0
			}
			if ld.logOffset > maxOffset {
				ld.logOffset = maxOffset
			}
			if ld.logOffset < 0 {
				ld.logOffset = 0
			}

			endIdx := totalFiltered - ld.logOffset
			startIdx := endIdx - maxRows
			if startIdx < 0 {
				startIdx = 0
			}

			for i := startIdx; i < endIdx; i++ {
				entry := filteredLogs[i]

				var levelBadge string
				switch entry.Level {
				case "ERR":
					levelBadge = "\033[1;31m[ERR ]\033[0m"
				case "WARN":
					levelBadge = "\033[1;33m[WARN]\033[0m"
				case "DEBUG":
					levelBadge = "\033[1;36m[DBUG]\033[0m"
				default:
					levelBadge = "\033[1;32m[INFO]\033[0m"
				}

				timeStr := entry.Timestamp
				if len(timeStr) > timeW {
					timeStr = timeStr[len(timeStr)-timeW:]
				}

				srcStr := entry.Source
				if len(srcStr) > srcW {
					srcStr = truncateAnsi(srcStr, srcW)
				}

				msgStr := entry.Message
				var msgColored string
				if entry.Level == "ERR" {
					msgColored = "\033[38;5;203m" + truncateAnsi(msgStr, msgW) + "\033[0m"
				} else if entry.Level == "WARN" {
					msgColored = "\033[38;5;215m" + truncateAnsi(msgStr, msgW) + "\033[0m"
				} else if entry.Level == "DEBUG" {
					msgColored = "\033[38;5;244m" + truncateAnsi(msgStr, msgW) + "\033[0m"
				} else {
					msgColored = "\033[38;5;252m" + truncateAnsi(msgStr, msgW) + "\033[0m"
				}

				row := fmt.Sprintf("\033[38;5;244m%-*s\033[0m %s \033[38;5;45m%-*s\033[0m %s",
					timeW, timeStr,
					levelBadge,
					srcW, srcStr,
					msgColored)
				logLines = append(logLines, row)
			}
		}
	}

	sourceTitle := metrics.LogsSource
	if sourceTitle == "" {
		sourceTitle = "System Log Stream"
	}

	filterBadge := ""
	if ld.logFilter != "" && ld.logFilter != "ALL" {
		filterBadge = fmt.Sprintf(" │ Filter: [%s]", ld.logFilter)
	}
	scrollBadge := ""
	if ld.logOffset > 0 {
		scrollBadge = fmt.Sprintf(" │ \033[1;33m▲ +%d\033[0m", ld.logOffset)
	}

	title := fmt.Sprintf("⬢ System Logs: %s (%d entries%s%s)", sourceTitle, totalLogs, filterBadge, scrollBadge)
	return drawBox(title, logLines, w, availableHeight, theme)
}

// -------------------------------------------------------------
// Rendering & String Formatting Helpers
// -------------------------------------------------------------

func runeCellWidth(r rune) int {
	// Zero-width characters (variation selectors, combining marks)
	if (r >= 0xFE00 && r <= 0xFE0F) || (r >= 0x0300 && r <= 0x036F) {
		return 0
	}
	// Common wide characters / emojis (2 cells)
	if (r >= 0x1F000 && r <= 0x1FFFF) ||
		(r >= 0x2600 && r <= 0x27BF) ||
		(r >= 0x2B50 && r <= 0x2B55) ||
		(r >= 0xFE10 && r <= 0xFE19) ||
		(r >= 0x1100 && r <= 0x115F) ||
		(r >= 0x2E80 && r <= 0x303E) ||
		(r >= 0x3040 && r <= 0x33BF) ||
		(r >= 0x4E00 && r <= 0x9FFF) ||
		(r >= 0xAC00 && r <= 0xD7AF) ||
		(r >= 0xF900 && r <= 0xFAFF) {
		return 2
	}
	// Standard single-width printable runes
	if r >= 0x20 {
		return 1
	}
	return 0
}

func visualLen(s string) int {
	width := 0
	inEscape := false
	for i := 0; i < len(s); {
		b := s[i]
		if b == 0x1b { // ESC
			inEscape = true
			i++
			continue
		}
		if inEscape {
			if (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') {
				inEscape = false
			}
			i++
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		width += runeCellWidth(r)
		i += size
	}
	return width
}

func truncateAnsi(s string, maxVisualLen int) string {
	if maxVisualLen <= 0 {
		return ""
	}
	if visualLen(s) <= maxVisualLen {
		return s
	}

	var sb strings.Builder
	sb.Grow(len(s) + 8)
	currentLen := 0
	inEscape := false

	for i := 0; i < len(s); {
		b := s[i]
		if b == 0x1b { // ESC
			inEscape = true
			sb.WriteByte(b)
			i++
			continue
		}
		if inEscape {
			sb.WriteByte(b)
			if (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') {
				inEscape = false
			}
			i++
			continue
		}

		r, size := utf8.DecodeRuneInString(s[i:])
		w := runeCellWidth(r)
		if currentLen+w <= maxVisualLen {
			sb.WriteString(s[i : i+size])
			currentLen += w
			i += size
		} else {
			break
		}
	}
	sb.WriteString("\033[0m")
	return sb.String()
}

func padLine(s string, targetWidth int) string {
	vLen := visualLen(s)
	if vLen < targetWidth {
		return s + strings.Repeat(" ", targetWidth-vLen)
	}
	if vLen > targetWidth {
		return truncateAnsi(s, targetWidth)
	}
	return s
}

func padLeft(s string, targetWidth int) string {
	vLen := visualLen(s)
	if vLen < targetWidth {
		return strings.Repeat(" ", targetWidth-vLen) + s
	}
	if vLen > targetWidth {
		return truncateAnsi(s, targetWidth)
	}
	return s
}

func drawBox(title string, lines []string, width int, height int, theme Theme) []string {
	var box []string

	borderColor := theme.Accent
	if borderColor == "" {
		borderColor = "\033[38;5;39m"
	}

	contentW := width - 4
	if contentW < 4 {
		contentW = 4
	}

	// 1. Top border with title
	titlePart := " " + title + " "
	if visualLen(titlePart) > contentW {
		titlePart = " " + truncateAnsi(title, contentW-2) + " "
	}
	topPrefix := borderColor + "╭─┤" + theme.Reset + "\033[1m" + titlePart + theme.Reset + borderColor + "├"
	prefixLen := visualLen(topPrefix)
	remTop := width - prefixLen - 1
	if remTop < 0 {
		remTop = 0
	}
	top := topPrefix + strings.Repeat("─", remTop) + "╮" + theme.Reset
	box = append(box, top)

	// 2. Content rows
	contentRows := height - 2
	if contentRows < 0 {
		contentRows = len(lines)
	}

	for i := 0; i < contentRows; i++ {
		var rowContent string
		if i < len(lines) {
			rowContent = lines[i]
		} else {
			rowContent = ""
		}
		padded := padLine(rowContent, contentW)
		box = append(box, borderColor+"│ "+theme.Reset+padded+borderColor+" │"+theme.Reset)
	}

	// 3. Bottom border
	bottomRem := width - 2
	if bottomRem < 0 {
		bottomRem = 0
	}
	bottom := borderColor + "╰" + strings.Repeat("─", bottomRem) + "╯" + theme.Reset
	box = append(box, bottom)

	return box
}

func printSideBySide(left []string, right []string, spacing int) []string {
	max := len(left)
	if len(right) > max {
		max = len(right)
	}

	leftW := 0
	if len(left) > 0 {
		leftW = visualLen(left[0])
	}
	rightW := 0
	if len(right) > 0 {
		rightW = visualLen(right[0])
	}

	spacer := strings.Repeat(" ", spacing)
	var rows []string

	for i := 0; i < max; i++ {
		var lPart string
		if i < len(left) {
			lPart = left[i]
		} else {
			lPart = strings.Repeat(" ", leftW)
		}

		var rPart string
		if i < len(right) {
			rPart = right[i]
		} else {
			rPart = strings.Repeat(" ", rightW)
		}

		rows = append(rows, fmt.Sprintf("%s%s%s", lPart, spacer, rPart))
	}
	return rows
}

func formatKeyVal(key string, val string, width int, theme Theme) string {
	keyPart := fmt.Sprintf("%s%-16s%s\033[90m:%s", theme.Key, key, theme.Reset, theme.Reset)
	const vLenKey = 17
	rem := width - vLenKey - 1
	if rem < 4 {
		rem = 4
	}
	valTrunc := truncateAnsi(val, rem)
	return padLine(fmt.Sprintf("%s \033[1;37m%s\033[0m", keyPart, valTrunc), width)
}

// drawCleanBar renders an ultra-clean, modern progress bar with sleek track
func drawCleanBar(percent float64, barW int) string {
	if percent < 0 {
		percent = 0
	} else if percent > 100 {
		percent = 100
	}

	if barW < 4 {
		barW = 4
	}
	filled := int(float64(barW) * (percent / 100.0))
	empty := barW - filled

	var color string
	if percent >= 80 {
		color = "\033[1;38;5;196m" // Bold Red
	} else if percent >= 50 {
		color = "\033[1;38;5;220m" // Amber Gold
	} else {
		color = "\033[38;5;48m" // Bright Mint Green
	}

	filledStr := color + strings.Repeat("■", filled) + "\033[0m"
	emptyStr := "\033[90m" + strings.Repeat("─", empty) + "\033[0m"

	return fmt.Sprintf("\033[90m[%s%s\033[90m]\033[0m \033[1;37m%3.0f%%\033[0m", filledStr, emptyStr, percent)
}

// drawMiniBar draws a tiny inline progress bar for the process table
func drawMiniBar(percent float64, barW int) string {
	if percent < 0 {
		percent = 0
	} else if percent > 100 {
		percent = 100
	}
	if barW < 4 {
		barW = 4
	}
	filled := int(float64(barW) * (percent / 100.0))
	empty := barW - filled

	var color string
	if percent >= 50 {
		color = "\033[1;38;5;196m"
	} else if percent >= 20 {
		color = "\033[1;38;5;220m"
	} else {
		color = "\033[38;5;48m"
	}

	return fmt.Sprintf("%s%s\033[90m%s\033[0m", color, strings.Repeat("■", filled), strings.Repeat("─", empty))
}

func formatTemp(t float64) string {
	color := "\033[38;5;48m" // Green
	if t >= 75 {
		color = "\033[1;38;5;196m" // Red
	} else if t >= 60 {
		color = "\033[1;38;5;220m" // Yellow
	}
	return fmt.Sprintf("%s%.1f °C\033[0m", color, t)
}

func formatShortBytes(b uint64) string {
	mb := float64(b) / (1024 * 1024)
	if mb < 1.0 {
		return fmt.Sprintf("%d B", b)
	}
	if mb < 1024 {
		return fmt.Sprintf("%.0fM", mb)
	}
	gb := mb / 1024
	return fmt.Sprintf("%.1fG", gb)
}
