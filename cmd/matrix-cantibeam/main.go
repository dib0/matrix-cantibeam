// matrix-cantibeam is a Matrix bridge for the chat of a Cantibeam Portal.
package main

import (
	"maunium.net/go/mautrix/bridgev2/matrix/mxmain"

	"github.com/dib0/matrix-cantibeam/pkg/connector"
)

// Set at build time with -ldflags -X.
var (
	Tag       = "unknown"
	Commit    = "unknown"
	BuildTime = "unknown"
)

var m = mxmain.BridgeMain{
	Name:        "matrix-cantibeam",
	URL:         "https://github.com/dib0/matrix-cantibeam",
	Description: "A Matrix bridge for the chat of a Cantibeam Portal.",
	Version:     "0.1.0",
	Connector:   &connector.Connector{},
}

func main() {
	m.InitVersion(Tag, Commit, BuildTime)
	m.Run()
}
