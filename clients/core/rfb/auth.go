// SPDX-License-Identifier: Apache-2.0

package rfb

import (
	"crypto/aes"
	"crypto/des" //nolint:gosec // G502: VNC authentication is defined in terms of DES
	"crypto/md5" //nolint:gosec // G501: Apple Remote Desktop authentication derives its key with MD5
	"crypto/rand"
	"crypto/subtle"
	"encoding/binary"
	"errors"
	"io"
	"math/big"
	"math/bits"
)

// vncEncrypt answers a VNC authentication challenge. The scheme is
// weak by today's standards; on the mesh it runs inside WireGuard and
// only keeps other mesh peers and local users out.
func vncEncrypt(password string, challenge []byte) ([]byte, error) {
	var key [8]byte
	copy(key[:], password)
	for i := range key {
		// VNC feeds each key byte to DES with its bits mirrored.
		key[i] = bits.Reverse8(key[i])
	}
	block, err := des.NewCipher(key[:]) //nolint:gosec // G405: required by the protocol
	if err != nil {
		return nil, err
	}
	out := make([]byte, 16)
	block.Encrypt(out[0:8], challenge[0:8])
	block.Encrypt(out[8:16], challenge[8:16])
	return out, nil
}

func serverVNCAuth(rw io.ReadWriter, password string) (bool, error) {
	challenge := make([]byte, 16)
	if _, err := rand.Read(challenge); err != nil {
		return false, err
	}
	if _, err := rw.Write(challenge); err != nil {
		return false, err
	}
	got := make([]byte, 16)
	if _, err := io.ReadFull(rw, got); err != nil {
		return false, err
	}
	want, err := vncEncrypt(password, challenge)
	if err != nil {
		return false, err
	}
	return subtle.ConstantTimeCompare(got, want) == 1, nil
}

func clientVNCAuth(rw io.ReadWriter, password string) error {
	challenge := make([]byte, 16)
	if _, err := io.ReadFull(rw, challenge); err != nil {
		return err
	}
	resp, err := vncEncrypt(password, challenge)
	if err != nil {
		return err
	}
	_, err = rw.Write(resp)
	return err
}

// ardKey derives the AES key both sides of an Apple Remote Desktop
// handshake use: MD5 of the Diffie-Hellman secret, left-padded to the
// modulus length.
func ardKey(secret *big.Int, keyLen int) []byte {
	buf := make([]byte, keyLen)
	secret.FillBytes(buf)
	sum := md5.Sum(buf) //nolint:gosec // G401: fixed by the protocol
	return sum[:]
}

func ecb(key, data []byte, encrypt bool) error {
	block, err := aes.NewCipher(key)
	if err != nil {
		return err
	}
	for i := 0; i+aes.BlockSize <= len(data); i += aes.BlockSize {
		if encrypt {
			block.Encrypt(data[i:], data[i:])
		} else {
			block.Decrypt(data[i:], data[i:])
		}
	}
	return nil
}

// clientARDAuth runs security type 30, the user name and password
// login of macOS Screen Sharing.
func clientARDAuth(rw io.ReadWriter, username, password string) error {
	var hdr [4]byte
	if _, err := io.ReadFull(rw, hdr[:]); err != nil {
		return err
	}
	gen := binary.BigEndian.Uint16(hdr[0:])
	keyLen := int(binary.BigEndian.Uint16(hdr[2:]))
	if keyLen < 16 || keyLen > 1024 {
		return errors.New("rfb: bad key length in ARD handshake")
	}
	buf := make([]byte, keyLen*2)
	if _, err := io.ReadFull(rw, buf); err != nil {
		return err
	}
	prime := new(big.Int).SetBytes(buf[:keyLen])
	serverPub := new(big.Int).SetBytes(buf[keyLen:])
	if prime.BitLen() < 64 || serverPub.Sign() <= 0 || serverPub.Cmp(prime) >= 0 {
		return errors.New("rfb: bad parameters in ARD handshake")
	}
	privBytes := make([]byte, keyLen)
	if _, err := rand.Read(privBytes); err != nil {
		return err
	}
	priv := new(big.Int).SetBytes(privBytes)
	pub := new(big.Int).Exp(big.NewInt(int64(gen)), priv, prime)
	secret := new(big.Int).Exp(serverPub, priv, prime)

	creds := make([]byte, 128)
	if _, err := rand.Read(creds); err != nil {
		return err
	}
	putARDString(creds[:64], username)
	putARDString(creds[64:], password)
	if err := ecb(ardKey(secret, keyLen), creds, true); err != nil {
		return err
	}
	out := make([]byte, keyLen)
	pub.FillBytes(out)
	_, err := rw.Write(append(creds, out...))
	return err
}

func putARDString(dst []byte, s string) {
	n := copy(dst[:len(dst)-1], s)
	dst[n] = 0
}

// ardPrime is the 1024-bit MODP group of RFC 2409 (Oakley group 2).
var ardPrime, _ = new(big.Int).SetString(
	"FFFFFFFFFFFFFFFFC90FDAA22168C234C4C6628B80DC1CD129024E088A67CC74"+
		"020BBEA63B139B22514A08798E3404DDEF9519B3CD3A431B302B0A6DF25F1437"+
		"4FE1356D6D51C245E485B576625E7EC6F44C42E9A637ED6B0BFF5CB6F406B7ED"+
		"EE386BFB5A899FA5AE9F24117C4B1FE649286651ECE65381FFFFFFFFFFFFFFFF", 16)

// serverARDAuth is the server half of security type 30. check decides
// whether the credentials are accepted.
func serverARDAuth(rw io.ReadWriter, check func(username, password string) bool) (bool, error) {
	const keyLen = 128
	privBytes := make([]byte, keyLen)
	if _, err := rand.Read(privBytes); err != nil {
		return false, err
	}
	priv := new(big.Int).SetBytes(privBytes)
	pub := new(big.Int).Exp(big.NewInt(2), priv, ardPrime)
	msg := make([]byte, 4+keyLen*2)
	binary.BigEndian.PutUint16(msg[0:], 2)
	binary.BigEndian.PutUint16(msg[2:], keyLen)
	ardPrime.FillBytes(msg[4 : 4+keyLen])
	pub.FillBytes(msg[4+keyLen:])
	if _, err := rw.Write(msg); err != nil {
		return false, err
	}
	in := make([]byte, 128+keyLen)
	if _, err := io.ReadFull(rw, in); err != nil {
		return false, err
	}
	clientPub := new(big.Int).SetBytes(in[128:])
	if clientPub.Sign() <= 0 || clientPub.Cmp(ardPrime) >= 0 {
		return false, nil
	}
	secret := new(big.Int).Exp(clientPub, priv, ardPrime)
	creds := in[:128]
	if err := ecb(ardKey(secret, keyLen), creds, false); err != nil {
		return false, err
	}
	return check(cString(creds[:64]), cString(creds[64:])), nil
}

func cString(b []byte) string {
	for i, c := range b {
		if c == 0 {
			return string(b[:i])
		}
	}
	return string(b)
}
