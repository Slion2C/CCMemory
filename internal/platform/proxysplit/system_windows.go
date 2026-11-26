//go:build windows

package proxysplit

import (
	"os"
	"path/filepath"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

const proxyRegistryPath = `Software\Microsoft\Windows\CurrentVersion\Internet Settings`

// Windows returns the System this feature uses in Local mode.
func Windows() System { return windowsSystem{} }

// DefaultOpsRoot is where operation records and backups live for the current user.
func DefaultOpsRoot() string {
	if dir := os.Getenv("LOCALAPPDATA"); dir != "" {
		return filepath.Join(dir, "AgentRepo", "proxysplit")
	}
	return ""
}

type windowsSystem struct{}

func (windowsSystem) ProxyState() (SystemProxyState, error) {
	key, err := registry.OpenKey(registry.CURRENT_USER, proxyRegistryPath, registry.QUERY_VALUE)
	if err != nil {
		return SystemProxyState{}, err
	}
	defer key.Close()

	state := SystemProxyState{}
	if value, _, err := key.GetIntegerValue("ProxyEnable"); err == nil {
		state.Enabled = value != 0
	}
	state.Server, _, _ = key.GetStringValue("ProxyServer")
	state.AutoConfig, _, _ = key.GetStringValue("AutoConfigURL")
	if override, _, err := key.GetStringValue("ProxyOverride"); err == nil {
		state.BypassPresent = true
		state.Bypass = SplitBypass(override)
	}
	state.OwningClient = owningClient(state.Server)
	return state, nil
}

// owningClient maps a proxy server to the client that normally uses that port.
func owningClient(server string) string {
	normalized := strings.ToLower(strings.TrimSpace(server))
	switch {
	case strings.Contains(normalized, ":7890"):
		return string(ClientFlClash)
	case strings.Contains(normalized, ":7897"):
		return string(ClientClashVerge)
	}
	return ""
}

func (windowsSystem) SetBypass(entries []string) error {
	key, err := registry.OpenKey(registry.CURRENT_USER, proxyRegistryPath, registry.SET_VALUE)
	if err != nil {
		return err
	}
	defer key.Close()
	return key.SetStringValue("ProxyOverride", JoinBypass(entries))
}

func (windowsSystem) RunningProcesses() ([]string, error) { return runningProcessNames() }

var (
	modkernel32                  = windows.NewLazySystemDLL("kernel32.dll")
	procCreateToolhelp32Snapshot = modkernel32.NewProc("CreateToolhelp32Snapshot")
	procProcess32FirstW          = modkernel32.NewProc("Process32FirstW")
	procProcess32NextW           = modkernel32.NewProc("Process32NextW")
)

type processEntry32 struct {
	Size              uint32
	Usage             uint32
	ProcessID         uint32
	DefaultHeapID     uintptr
	ModuleID          uint32
	Threads           uint32
	ParentProcessID   uint32
	PriorityClassBase int32
	Flags             uint32
	ExeFile           [windows.MAX_PATH]uint16
}

// runningProcessNames lists executable names without touching process handles,
// so it needs no privileges beyond enumerating the current user's session.
func runningProcessNames() ([]string, error) {
	const th32csSnapProcess = 0x00000002
	handle, _, err := procCreateToolhelp32Snapshot.Call(th32csSnapProcess, 0)
	if windows.Handle(handle) == windows.InvalidHandle {
		return nil, err
	}
	defer windows.CloseHandle(windows.Handle(handle))

	entry := processEntry32{Size: uint32(unsafe.Sizeof(processEntry32{}))}
	ok, _, _ := procProcess32FirstW.Call(handle, uintptr(unsafe.Pointer(&entry)))
	names := make([]string, 0, 64)
	for ok != 0 {
		names = append(names, windows.UTF16ToString(entry.ExeFile[:]))
		entry.Size = uint32(unsafe.Sizeof(processEntry32{}))
		ok, _, _ = procProcess32NextW.Call(handle, uintptr(unsafe.Pointer(&entry)))
	}
	return names, nil
}

var (
	modversion                 = windows.NewLazySystemDLL("version.dll")
	procGetFileVersionInfoSize = modversion.NewProc("GetFileVersionInfoSizeW")
	procGetFileVersionInfo     = modversion.NewProc("GetFileVersionInfoW")
	procVerQueryValue          = modversion.NewProc("VerQueryValueW")
)

// fixedFileInfo mirrors VS_FIXEDFILEINFO; only the version words are read.
type fixedFileInfo struct {
	Signature        uint32
	StrucVersion     uint32
	FileVersionMS    uint32
	FileVersionLS    uint32
	ProductVersionMS uint32
	ProductVersionLS uint32
	FileFlagsMask    uint32
	FileFlags        uint32
	FileOS           uint32
	FileType         uint32
	FileSubtype      uint32
	FileDateMS       uint32
	FileDateLS       uint32
}

// fileVersion reads the executable's product version, or returns empty when the
// file has no version resource. It must not guess a version: the Clash Verge Rev
// write path is gated on this exact string.
func fileVersion(path string) string {
	pointer, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return ""
	}
	size, _, _ := procGetFileVersionInfoSize.Call(uintptr(unsafe.Pointer(pointer)), 0)
	if size == 0 {
		return ""
	}
	buffer := make([]byte, size)
	ok, _, _ := procGetFileVersionInfo.Call(uintptr(unsafe.Pointer(pointer)), 0, size, uintptr(unsafe.Pointer(&buffer[0])))
	if ok == 0 {
		return ""
	}
	root, err := windows.UTF16PtrFromString(`\`)
	if err != nil {
		return ""
	}
	var info *fixedFileInfo
	var length uint32
	ok, _, _ = procVerQueryValue.Call(
		uintptr(unsafe.Pointer(&buffer[0])),
		uintptr(unsafe.Pointer(root)),
		uintptr(unsafe.Pointer(&info)),
		uintptr(unsafe.Pointer(&length)),
	)
	if ok == 0 || info == nil {
		return ""
	}
	major := info.ProductVersionMS >> 16
	minor := info.ProductVersionMS & 0xffff
	patch := info.ProductVersionLS >> 16
	build := info.ProductVersionLS & 0xffff
	if major == 0 && minor == 0 && patch == 0 && build == 0 {
		return ""
	}
	version := itoa(uint32(major)) + "." + itoa(uint32(minor)) + "." + itoa(uint32(patch))
	if build != 0 {
		version += "+" + itoa(uint32(build))
	}
	return version
}

func itoa(value uint32) string {
	if value == 0 {
		return "0"
	}
	var digits [10]byte
	index := len(digits)
	for value > 0 {
		index--
		digits[index] = byte('0' + value%10)
		value /= 10
	}
	return string(digits[index:])
}

// ClientInfo locates one client's config and executable for this user.
func (windowsSystem) ClientInfo(client Client) ClientInfo {
	appData := os.Getenv("APPDATA")
	localAppData := os.Getenv("LOCALAPPDATA")
	switch client {
	case ClientFlClash:
		configPath := filepath.Join(appData, "com.follow", "clash", "shared_preferences.json")
		candidates := []string{
			filepath.Join(localAppData, "Programs", "FlClash", "FlClash.exe"),
			filepath.Join(localAppData, "FlClash", "FlClash.exe"),
			"D:\\FlClash\\FlClash.exe",
			filepath.Join("C:\\Program Files", "FlClash", "FlClash.exe"),
		}
		info := ClientInfo{ProcessNames: []string{"FlClash.exe", "FlClashCore.exe"}}
		if _, err := os.Stat(configPath); err == nil {
			info.Installed = true
			info.ConfigPath = configPath
		}
		if exe := firstExisting(candidates); exe != "" {
			info.ExePath = exe
			info.Version = fileVersion(exe)
		}
		return info
	case ClientClashVerge:
		configPath := filepath.Join(appData, "io.github.clash-verge-rev.clash-verge-rev", "verge.yaml")
		candidates := []string{
			filepath.Join(localAppData, "Programs", "clash-verge", "Clash Verge.exe"),
			filepath.Join("C:\\Program Files", "Clash Verge", "Clash Verge.exe"),
		}
		info := ClientInfo{ProcessNames: []string{"clash-verge.exe", "clash-verge-service.exe"}}
		if _, err := os.Stat(configPath); err == nil {
			info.Installed = true
			info.ConfigPath = configPath
		}
		if exe := firstExisting(candidates); exe != "" {
			info.ExePath = exe
			info.Version = fileVersion(exe)
		}
		return info
	}
	return ClientInfo{}
}

func firstExisting(paths []string) string {
	for _, path := range paths {
		if path == "" {
			continue
		}
		if _, err := os.Stat(path); err == nil {
			return path
		}
	}
	return ""
}
