// Package version holds build information.
package version

// Version is overridden at build time with
// -ldflags "-X github.com/jughodorf/beamwg-vpn/internal/version.Version=1.2.3".
var Version = "0.1.0-dev"

// Product is the user visible product name.
const Product = "BeamWG"
