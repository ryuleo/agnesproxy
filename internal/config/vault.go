package config

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
)

// ---- key 密文保险库（FR-1.9）----
//
// 防护目标（用户拍板：防君子）：key 在磁盘上不再是明文，拿到文件的人
// 不能直接读走 key；解密钥匙编译进二进制且拆成两份异或存放，
// `strings` 扫不出来，要提取得做逆向。它防不了「拿到二进制且肯下功夫逆向」
// 的对手 —— 那是 DPAPI/主密码档位的事，本产品形态（无人值守托盘、开机自启）
// 不引入。真正的边界纪律在别处：日志零明文（NFR-4.6）、/reveal 强制登录、
// state.json 从不含 key。

// vaultA / vaultB 是密钥的两个异或分片：key = A ⊕ B。
// 两片单独拿走都还原不出密钥；改其中任意一位，解密测试（TestKeysBlobRoundTrip
// 变异验证）立刻 FAIL。
var (
	vaultA = mustHex("846612ef48c87bf4d3899e368cec4ae15b413816be9fc6514b905198e9a40adb")
	vaultB = mustHex("b348a0138c857b9e62e91659820d54f4503692c5d5c5c8657000142e771213c3")
)

func mustHex(s string) []byte {
	b, err := hex.DecodeString(s)
	if err != nil {
		panic("config: 内置密钥分片损坏: " + err.Error())
	}
	return b
}

func vaultKey() []byte {
	k := make([]byte, len(vaultA))
	for i := range k {
		k[i] = vaultA[i] ^ vaultB[i]
	}
	return k
}

const (
	// KeysBlobFormat 当前密文格式版本。改格式必须同步 LoadKeysBlob 的兼容分支。
	KeysBlobFormat = "enc-v1"
	// vaultAD 是 GCM 的附加认证数据：把用途绑进密文，防止密文被挪去别处解密。
	vaultAD = "agnesproxy-keys-v1"
)

// KeysBlob 是 config.json 里 key 行集合的密文形态。
// 明文内容 = 旧 key.txt 的行集合（同样的 `key@host` 行格式，解析器复用）。
type KeysBlob struct {
	Format string `json:"format"`
	Data   string `json:"data"`
}

// SealKeysRows 把明文行集合加密成可落盘的 blob。
func SealKeysRows(rows []byte) (*KeysBlob, error) {
	if len(rows) == 0 {
		return nil, nil
	}
	block, err := aes.NewCipher(vaultKey())
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	ct := gcm.Seal(nonce, nonce, rows, []byte(vaultAD))
	return &KeysBlob{Format: KeysBlobFormat, Data: base64.StdEncoding.EncodeToString(ct)}, nil
}

// OpenKeysRows 解密 blob，还原明文行集合。nil blob ⇒ (nil, nil)（还没有 key）。
func (b *KeysBlob) OpenKeysRows() ([]byte, error) {
	if b == nil || b.Data == "" {
		return nil, nil
	}
	if b.Format != KeysBlobFormat {
		return nil, fmt.Errorf("key 密文格式 %q 不认识（本程序支持 %s）", b.Format, KeysBlobFormat)
	}
	raw, err := base64.StdEncoding.DecodeString(b.Data)
	if err != nil {
		return nil, fmt.Errorf("key 密文不是合法 base64: %w", err)
	}
	block, err := aes.NewCipher(vaultKey())
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	if len(raw) < gcm.NonceSize() {
		return nil, errors.New("key 密文太短，已损坏")
	}
	nonce, ct := raw[:gcm.NonceSize()], raw[gcm.NonceSize():]
	rows, err := gcm.Open(nil, nonce, ct, []byte(vaultAD))
	if err != nil {
		return nil, errors.New("key 密文解密失败（文件被改坏，或不是这份程序加密的）")
	}
	return rows, nil
}
