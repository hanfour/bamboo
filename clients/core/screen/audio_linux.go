// SPDX-License-Identifier: Apache-2.0

//go:build linux

package screen

import (
	"os"
	"os/exec"
	"os/user"
	"strconv"
	"syscall"
)

// setAudioUser makes cmd run as owner, with the environment a sound
// client needs to find that user's sound server. A root process has
// neither the user's runtime directory nor the server's cookie, and
// the server refuses other users.
func setAudioUser(cmd *exec.Cmd, owner *[2]int) {
	if owner == nil || owner[0] == os.Geteuid() || owner[0] < 0 || owner[1] < 0 {
		return
	}
	uid, gid := owner[0], owner[1]
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Credential: &syscall.Credential{Uid: uint32(uid), Gid: uint32(gid)}, //nolint:gosec // G115: checked non-negative above
	}
	cmd.Dir = "/"
	env := []string{
		"PATH=" + os.Getenv("PATH"),
		"LANG=C",
		"XDG_RUNTIME_DIR=/run/user/" + strconv.Itoa(uid),
	}
	if u, err := user.LookupId(strconv.Itoa(uid)); err == nil {
		env = append(env, "HOME="+u.HomeDir, "USER="+u.Username, "LOGNAME="+u.Username)
	}
	cmd.Env = env
}
