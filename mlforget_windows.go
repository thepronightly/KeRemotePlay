//go:build windows

package main

import (
	"strings"

	"golang.org/x/sys/windows/registry"
)

const mlHostsKey = `Software\Moonlight Game Streaming Project\Moonlight\hosts`

// mlForgetBridgeHosts makes Moonlight forget its old pairing with every host it
// reached through a KeRemotePlay bridge (a 127.x address), so the next "pair"
// really asks for a PIN.
//
// The host removes all of Sunshine's pairings when it starts and when a session
// ends, but Moonlight keeps the host's certificate and still thinks it is
// paired: it then only knocks with its old certificate ("Client certificate
// identity is not paired" in Sunshine's log) and never sends the PIN request.
// Moonlight treats a host without a saved certificate as not paired.
func mlForgetBridgeHosts() int { return mlForgetBridgeHostsIn(mlHostsKey) }

func mlForgetBridgeHostsIn(path string) int {
	hosts, err := registry.OpenKey(registry.CURRENT_USER, path, registry.ENUMERATE_SUB_KEYS)
	if err != nil {
		return 0
	}
	names, _ := hosts.ReadSubKeyNames(-1)
	hosts.Close()

	type entry struct{ name, uuid, addr string }
	var entries []entry
	for _, n := range names {
		k, err := registry.OpenKey(registry.CURRENT_USER, path+`\`+n, registry.QUERY_VALUE)
		if err != nil {
			continue
		}
		uuid, _, _ := k.GetStringValue("uuid")
		addr, _, _ := k.GetStringValue("manualaddress")
		k.Close()
		entries = append(entries, entry{n, uuid, addr})
	}
	// Only KeRemotePlay's bridges use loopback addresses. Other entries with the
	// same host id are cleared too: Moonlight merges entries by id.
	ids := map[string]bool{}
	for _, e := range entries {
		if strings.HasPrefix(e.addr, "127.") && e.uuid != "" {
			ids[e.uuid] = true
		}
	}
	cleared := 0
	for _, e := range entries {
		if !strings.HasPrefix(e.addr, "127.") && !ids[e.uuid] {
			continue
		}
		k, err := registry.OpenKey(registry.CURRENT_USER, path+`\`+e.name, registry.SET_VALUE)
		if err != nil {
			continue
		}
		if k.DeleteValue("srvcert") == nil {
			cleared++
		}
		k.Close()
	}
	return cleared
}
