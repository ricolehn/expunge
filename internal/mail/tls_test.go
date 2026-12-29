package mail

import (
	"crypto/tls"

	"github.com/ricolehn/expunge/internal/testmail"
)

func testTLS(g *testmail.Gmail) *tls.Config { return &tls.Config{RootCAs: g.RootCAs} }
