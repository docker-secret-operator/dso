//go:build dsotest

package cli

// realCentralAuthority is the production authority; tests of central command behaviour run without a writer
// (the dsotest bypass), and the release test restores it.
var realCentralAuthority = centralAuthority

func init() { centralAuthority = func() (func(), error) { return func() {}, nil } }
