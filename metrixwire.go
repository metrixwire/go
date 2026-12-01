// Package metrixwire is the MetrixWire APM SDK for Go.
//
// It is zero-config: build with the metrixwire-go command instead of go, and
// every HTTP request, database query, outbound HTTP call, Redis command and
// panic is traced automatically, with no change to the application's code:
//
//	go install github.com/metrixwire/go/cmd/metrixwire-go@latest
//	METRIXWIRE_KEY=mw_... metrixwire-go run .
//
// When the build cannot go through metrixwire-go (Bazel, a custom toolchain),
// importing this package and wrapping the server handler and the database
// with [Wrap] and [Open] boots the same automatic instrumentation. There is no
// manual span API.
package metrixwire

import (
	"os"
	"sync"
)

// Version is the SDK version, kept in lockstep with every other MetrixWire SDK.
const Version = "1.5.1"

const modulePath = "github.com/metrixwire/go"

// sdk is the process-wide state, set up when the package is initialized.
var sdk struct {
	cfg       config
	transport *transport
}

// hooked records which standard-library hooks metrixwire-go compiled in. A
// file it adds at build time sets these from a package-level initializer, so
// they are known before init runs.
var hooked struct{ server, client, sql, exit bool }

var warnOnce sync.Once

func init() {
	sdk.cfg = loadConfig()
	sdk.transport = newTransport(sdk.cfg)
	if !sdk.cfg.enabled {
		if os.Getenv("METRIXWIRE_KEY") == "" && parseBool(os.Getenv("METRIXWIRE_ENABLED"), true) {
			warnOnce.Do(func() { os.Stderr.WriteString("MetrixWire: no API key (METRIXWIRE_KEY) set — SDK disabled.\n") })
		}
		return
	}
	if !hooked.client {
		// Without the build-time hooks, outbound calls are still covered for every
		// client that uses the default transport.
		installDefaultTransport()
	}
	installHooks()
}

func enabled() bool { return sdk.cfg.enabled }
