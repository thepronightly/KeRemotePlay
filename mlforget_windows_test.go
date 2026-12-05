//go:build windows

package main

import (
	"testing"

	"golang.org/x/sys/windows/registry"
)

func TestMlForgetBridgeHosts(t *testing.T) {
	const base = `Software\KeRemotePlayTest\hosts`
	t.Cleanup(func() {
		for _, n := range []string{"1", "2", "3"} {
			_ = registry.DeleteKey(registry.CURRENT_USER, base+`\`+n)
		}
		_ = registry.DeleteKey(registry.CURRENT_USER, base)
		_ = registry.DeleteKey(registry.CURRENT_USER, `Software\KeRemotePlayTest`)
	})
	put := func(n, uuid, addr string) {
		k, _, err := registry.CreateKey(registry.CURRENT_USER, base+`\`+n, registry.ALL_ACCESS)
		if err != nil {
			t.Fatal(err)
		}
		defer k.Close()
		_ = k.SetStringValue("uuid", uuid)
		_ = k.SetStringValue("manualaddress", addr)
		_ = k.SetStringValue("srvcert", "@ByteArray(cert)")
	}
	put("1", "AAA", "127.65.162.122") // bridge entry
	put("2", "AAA", "")               // same host, found another way
	put("3", "BBB", "192.168.1.20")   // someone's own Sunshine: untouched

	if n := mlForgetBridgeHostsIn(base); n != 2 {
		t.Fatalf("cleared %d, want 2", n)
	}
	has := func(n string) bool {
		k, err := registry.OpenKey(registry.CURRENT_USER, base+`\`+n, registry.QUERY_VALUE)
		if err != nil {
			t.Fatal(err)
		}
		defer k.Close()
		_, _, err = k.GetStringValue("srvcert")
		return err == nil
	}
	if has("1") || has("2") || !has("3") {
		t.Fatalf("srvcert left: 1=%v 2=%v 3=%v", has("1"), has("2"), has("3"))
	}
	if n := mlForgetBridgeHostsIn(`Software\KeRemotePlayTest\missing`); n != 0 {
		t.Fatalf("missing key cleared %d", n)
	}
}
