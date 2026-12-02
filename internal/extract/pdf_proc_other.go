//go:build !unix

package extract

import (
	"os/exec"
	"time"
)

func configureCancelableCmd(cmd *exec.Cmd) {
	cmd.WaitDelay = 3 * time.Second
}
