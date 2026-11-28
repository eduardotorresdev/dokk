package main

import (
	"crypto/hmac"
	"crypto/sha1"
	"crypto/subtle"
	"encoding/binary"
	"fmt"
	"time"
)

// TOTP (RFC 6238) só com a biblioteca padrão: HMAC-SHA1, 6 dígitos, passo de
// 30 s — o que todo app autenticador entende.
const (
	totpPeriod = 30
	totpDigits = 6
)

// hotp é o HOTP do RFC 4226 (truncamento dinâmico).
func hotp(secret []byte, counter uint64, digits int) string {
	var msg [8]byte
	binary.BigEndian.PutUint64(msg[:], counter)
	mac := hmac.New(sha1.New, secret)
	mac.Write(msg[:])
	sum := mac.Sum(nil)
	off := sum[len(sum)-1] & 0xf
	v := binary.BigEndian.Uint32(sum[off:off+4]) & 0x7fffffff
	mod := uint32(1)
	for range digits {
		mod *= 10
	}
	return fmt.Sprintf("%0*d", digits, v%mod)
}

// totpVerify aceita o código do passo atual ou de um vizinho (±1, relógio
// torto) e devolve o passo que bateu. last é o último passo já aceito para
// este usuário: um código desse passo ou de um anterior é replay e não vale.
func totpVerify(secret []byte, code string, now time.Time, last int64) (int64, bool) {
	cur := now.Unix() / totpPeriod
	match := int64(-1)
	for step := cur - 1; step <= cur+1; step++ {
		if step >= 0 && subtle.ConstantTimeCompare([]byte(hotp(secret, uint64(step), totpDigits)), []byte(code)) == 1 {
			match = step
		}
	}
	if len(secret) == 0 || match < 0 || match <= last {
		return 0, false
	}
	return match, true
}
