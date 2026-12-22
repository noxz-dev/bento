// Package e2e proves Bento on real Docker. It holds tests only.
//
// The suite builds the real binaries and runs them as processes: one control
// process and two runners that share the Docker daemon of this machine. The lab
// plays the Git host, the pipelines and the registry, so nothing outside the
// machine is needed. Everything it creates starts with the lab's random prefix
// and is removed at the end, also after a failure.
//
// Run it with make test-e2e.
package e2e
