//go:build !windows

package main

// mlForgetBridgeHosts: Moonlight's saved hosts live in the Windows registry;
// elsewhere there is nothing to clear.
func mlForgetBridgeHosts() int { return 0 }
