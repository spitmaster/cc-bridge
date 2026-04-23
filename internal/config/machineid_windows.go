//go:build windows

package config

import "golang.org/x/sys/windows/registry"

// machineID reads HKLM\SOFTWARE\Microsoft\Cryptography\MachineGuid. Falls back
// to a fixed string when the registry key is unavailable (CI, dev boxes).
func machineID() string {
	k, err := registry.OpenKey(registry.LOCAL_MACHINE,
		`SOFTWARE\Microsoft\Cryptography`, registry.QUERY_VALUE|registry.WOW64_64KEY)
	if err != nil {
		return "cc-bridge-fallback-machine-id"
	}
	defer k.Close()
	guid, _, err := k.GetStringValue("MachineGuid")
	if err != nil || guid == "" {
		return "cc-bridge-fallback-machine-id"
	}
	return guid
}
