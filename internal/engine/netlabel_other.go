//go:build !darwin

package engine

// interfaceLabels: Windows' interface names are already friendly ("Wi-Fi",
// "Ethernet 2"); on Linux, names are guessed from their prefixes.
func interfaceLabels() map[string]string { return map[string]string{} }
