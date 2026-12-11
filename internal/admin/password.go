// 管理密码：只在「面板要暴露到局域网」时才有意义（本机自用默认不要密码）。
//
// 存储格式（单行，可人读、可换算法）：
//
//	pbkdf2-sha256$<iter>$<salthex>$<dkhex>
//
// 为什么自己写 PBKDF2 而不引 golang.org/x/crypto：这里只有二十来行、有公开测试
// 向量可对（见 password_test.go），而多一个依赖就多一条供应链与体积
// （FR-11.13 要求 go.mod 的 require 块 ≤4 行）。
package admin

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"strconv"
	"strings"
)

const (
	// 10 万轮在本机约 20–40ms：手机输密码时完全无感，暴力破解成本却够高。
	// 注意这个数字会随年份偏小，格式里带 iter 就是为了以后能只升不降。
	passwordIterations = 100000
	passwordSaltLen    = 16
	passwordKeyLen     = 32
	passwordScheme     = "pbkdf2-sha256"
)

// ErrBadPasswordFormat 表示存量摘要不是本程序写的（换过算法 / 被手改过）。
var ErrBadPasswordFormat = errors.New("admin: 密码摘要格式无法识别")

// weakPasswords 是「秒破」名单。故意很短：真正的门槛是「必须设密码」，
// 而不是「必须设复杂密码」——后者只会把密码赶到便签纸上。
var weakPasswords = map[string]bool{
	"12345678": true, "123456789": true, "1234567890": true, "password": true,
	"passw0rd": true, "qwertyui": true, "qwerty123": true, "admin123": true,
	"88888888": true, "66666666": true, "agnesproxy": true, "iloveyou": true,
}

// ValidatePasswordPolicy 只挡「明摆着会被秒破」的几种（太短 / 全同字符 / 名单内）。
func ValidatePasswordPolicy(pw string) error {
	r := []rune(pw)
	if len(r) < 8 {
		return errors.New("密码至少 8 个字符")
	}
	if len(r) > 128 {
		return errors.New("密码过长（最多 128 个字符）")
	}
	allSame := true
	for _, c := range r[1:] {
		if c != r[0] {
			allSame = false
			break
		}
	}
	if allSame {
		return errors.New("密码不能是同一个字符重复")
	}
	if weakPasswords[strings.ToLower(string(r))] {
		return errors.New("这个密码太常见了，换一个")
	}
	return nil
}

// HashPassword 生成可直接落盘的摘要串。
func HashPassword(pw string) (string, error) {
	salt := make([]byte, passwordSaltLen)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	dk := pbkdf2SHA256([]byte(pw), salt, passwordIterations, passwordKeyLen)
	return passwordScheme + "$" + strconv.Itoa(passwordIterations) + "$" +
		hex.EncodeToString(salt) + "$" + hex.EncodeToString(dk), nil
}

// VerifyPassword 恒时比较；encoded 为空（没设密码）或格式坏都返回 false。
func VerifyPassword(encoded, pw string) bool {
	parts := strings.Split(encoded, "$")
	if len(parts) != 4 || parts[0] != passwordScheme {
		return false
	}
	iter, err := strconv.Atoi(parts[1])
	if err != nil || iter < 1 || iter > 10_000_000 {
		return false
	}
	salt, err := hex.DecodeString(parts[2])
	if err != nil || len(salt) == 0 {
		return false
	}
	want, err := hex.DecodeString(parts[3])
	if err != nil || len(want) == 0 {
		return false
	}
	got := pbkdf2SHA256([]byte(pw), salt, iter, len(want))
	return subtle.ConstantTimeCompare(got, want) == 1
}

// pbkdf2SHA256 是 RFC 2898 的 PBKDF2，PRF 固定 HMAC-SHA256。
func pbkdf2SHA256(password, salt []byte, iter, keyLen int) []byte {
	prf := hmac.New(sha256.New, password)
	hashLen := prf.Size()
	blocks := (keyLen + hashLen - 1) / hashLen

	out := make([]byte, 0, blocks*hashLen)
	buf := make([]byte, 4)
	u := make([]byte, hashLen)
	for block := 1; block <= blocks; block++ {
		prf.Reset()
		prf.Write(salt)
		buf[0] = byte(block >> 24)
		buf[1] = byte(block >> 16)
		buf[2] = byte(block >> 8)
		buf[3] = byte(block)
		prf.Write(buf)
		u = prf.Sum(u[:0])

		t := make([]byte, hashLen)
		copy(t, u)
		for i := 1; i < iter; i++ {
			prf.Reset()
			prf.Write(u)
			u = prf.Sum(u[:0])
			for j := range t {
				t[j] ^= u[j]
			}
		}
		out = append(out, t...)
	}
	return out[:keyLen]
}
