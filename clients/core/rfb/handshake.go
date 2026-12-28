// SPDX-License-Identifier: Apache-2.0

package rfb

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"slices"
)

const (
	version38 = "RFB 003.008\n"
	version37 = "RFB 003.007\n"
	version33 = "RFB 003.003\n"
)

// ErrAuthFailed is returned by the server when a viewer sends the
// wrong password.
var ErrAuthFailed = errors.New("rfb: authentication failed")

// readVersion returns the minor version the peer announced.
func readVersion(r io.Reader) (int, error) {
	var b [12]byte
	if _, err := io.ReadFull(r, b[:]); err != nil {
		return 0, err
	}
	var major, minor int
	if _, err := fmt.Sscanf(string(b[:]), "RFB %03d.%03d\n", &major, &minor); err != nil || major != 3 {
		return 0, errors.New("rfb: not an RFB 3.x peer")
	}
	return minor, nil
}

func writeReason(w io.Writer, reason string) error {
	buf := binary.BigEndian.AppendUint32(nil, uint32(len(reason)))
	_, err := w.Write(append(buf, reason...))
	return err
}

func readReason(r io.Reader) string {
	var n [4]byte
	if _, err := io.ReadFull(r, n[:]); err != nil {
		return ""
	}
	l := binary.BigEndian.Uint32(n[:])
	if l > 4096 {
		return ""
	}
	buf := make([]byte, l)
	if _, err := io.ReadFull(r, buf); err != nil {
		return ""
	}
	return string(buf)
}

// ServerHandshake runs the version and security phases as a server.
// With an empty password the viewer is admitted without
// authentication; the caller is expected to have checked who is
// connecting. It returns after the security result is sent.
func ServerHandshake(rw io.ReadWriter, password string) error {
	if _, err := io.WriteString(rw, version38); err != nil {
		return err
	}
	minor, err := readVersion(rw)
	if err != nil {
		return err
	}
	sec := SecNone
	if password != "" {
		sec = SecVNCAuth
	}
	if minor < 7 {
		// 3.3: the server picks the type.
		if _, err := rw.Write([]byte{0, 0, 0, sec}); err != nil {
			return err
		}
	} else {
		if _, err := rw.Write([]byte{1, sec}); err != nil {
			return err
		}
		var choice [1]byte
		if _, err := io.ReadFull(rw, choice[:]); err != nil {
			return err
		}
		if choice[0] != sec {
			return errors.New("rfb: viewer chose a security type that was not offered")
		}
	}
	ok := true
	if sec == SecVNCAuth {
		if ok, err = serverVNCAuth(rw, password); err != nil {
			return err
		}
	}
	if sec == SecNone && minor < 8 {
		// Before 3.8 no result follows the None type.
		return nil
	}
	if ok {
		_, err = rw.Write([]byte{0, 0, 0, 0})
		return err
	}
	if _, err := rw.Write([]byte{0, 0, 0, 1}); err != nil {
		return err
	}
	if minor >= 8 {
		_ = writeReason(rw, "Authentication failed")
	}
	return ErrAuthFailed
}

// Credentials log a client in to an RFB server. Username is used by
// Apple Remote Desktop authentication only.
type Credentials struct {
	Username string
	Password string
}

// AuthError reports that the server wants credentials the caller did
// not supply, or rejected the ones it got.
type AuthError struct {
	// Types are the security types the server offered.
	Types []byte
	// Rejected is true when credentials were sent and refused.
	Rejected bool
	Reason   string
}

func (e *AuthError) Error() string {
	if e.Rejected {
		if e.Reason != "" {
			return "rfb: login rejected: " + e.Reason
		}
		return "rfb: login rejected"
	}
	return "rfb: the server requires a login"
}

// NeedsUsername reports whether the server only takes a user name and
// password, as macOS does unless a VNC password is set.
func (e *AuthError) NeedsUsername() bool {
	return slices.Contains(e.Types, SecARD) && !slices.Contains(e.Types, SecVNCAuth)
}

// ClientHandshake runs the version and security phases as a client and
// returns once the server accepted the login. The connection is then
// positioned at ClientInit.
func ClientHandshake(rw io.ReadWriter, cred *Credentials) error {
	minor, err := readVersion(rw)
	if err != nil {
		return err
	}
	reply := version33
	switch {
	case minor >= 8:
		minor, reply = 8, version38
	case minor == 7:
		reply = version37
	default:
		minor = 3
	}
	if _, err := io.WriteString(rw, reply); err != nil {
		return err
	}

	var types []byte
	if minor == 3 {
		var t [4]byte
		if _, err := io.ReadFull(rw, t[:]); err != nil {
			return err
		}
		if v := binary.BigEndian.Uint32(t[:]); v == 0 {
			return fmt.Errorf("rfb: server refused the connection: %s", readReason(rw))
		} else if v > 255 {
			return errors.New("rfb: bad security type")
		}
		types = []byte{t[3]}
	} else {
		var n [1]byte
		if _, err := io.ReadFull(rw, n[:]); err != nil {
			return err
		}
		if n[0] == 0 {
			return fmt.Errorf("rfb: server refused the connection: %s", readReason(rw))
		}
		types = make([]byte, n[0])
		if _, err := io.ReadFull(rw, types); err != nil {
			return err
		}
	}

	var chosen byte
	switch {
	case slices.Contains(types, SecNone):
		chosen = SecNone
	case cred == nil:
		return &AuthError{Types: types}
	case cred.Username != "" && slices.Contains(types, SecARD):
		chosen = SecARD
	case slices.Contains(types, SecVNCAuth):
		chosen = SecVNCAuth
	case slices.Contains(types, SecARD):
		return &AuthError{Types: types}
	default:
		return fmt.Errorf("rfb: no supported security type in %v", types)
	}
	if minor != 3 {
		if _, err := rw.Write([]byte{chosen}); err != nil {
			return err
		}
	}
	switch chosen {
	case SecVNCAuth:
		err = clientVNCAuth(rw, cred.Password)
	case SecARD:
		err = clientARDAuth(rw, cred.Username, cred.Password)
	}
	if err != nil {
		return err
	}
	if chosen == SecNone && minor < 8 {
		return nil
	}
	var res [4]byte
	if _, err := io.ReadFull(rw, res[:]); err != nil {
		return err
	}
	if binary.BigEndian.Uint32(res[:]) != 0 {
		ae := &AuthError{Types: types, Rejected: true}
		if minor >= 8 {
			ae.Reason = readReason(rw)
		}
		return ae
	}
	return nil
}
