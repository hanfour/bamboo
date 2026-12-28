// SPDX-License-Identifier: Apache-2.0

//go:build !linux

package screen

import "os/exec"

// setAudioUser does nothing here: capture as another user is
// implemented for Linux only.
func setAudioUser(_ *exec.Cmd, _ *[2]int) {}
