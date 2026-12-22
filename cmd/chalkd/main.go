// Command chalkd is the chalkos node agent for images without a flavor. A flavor has its own
// program, which passes its plugin to daemon.Main.
package main

import "github.com/chalkos-dev/chalkos/pkg/chalkd/daemon"

func main() {
	daemon.Main()
}
