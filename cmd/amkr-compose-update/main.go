// Command amkr-compose-update is installed on the Linux Docker host, never inside AMKR.
package main

import (
	"fmt"
	"os"

	"github.com/Sparrived/auto-model-key-router/internal/composeupdate"
)

func main() {
	if len(os.Args) == 3 && os.Args[1] == "dry-run" {
		if err := composeupdate.DryRun(os.Args[2]); err != nil {
			fmt.Fprintln(os.Stderr, "preflight failed:", err)
			os.Exit(1)
		}
		fmt.Println("preflight ok; no pull, stop or recreation performed")
		return
	}
	if len(os.Args) != 2 || (os.Args[1] != "serve" && os.Args[1] != "recover") {
		fmt.Fprintln(os.Stderr, "usage: amkr-compose-update serve|recover|dry-run X.Y.Z")
		os.Exit(2)
	}
	if err := composeupdate.Run(os.Args[1]); err != nil {
		fmt.Fprintln(os.Stderr, "compose helper failed; check host policy, permissions and state:", err)
		os.Exit(1)
	}
}
