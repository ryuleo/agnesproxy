package config

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

// FR-1.9 的三条底线测试：往返一致、落盘无明文、密文防篡改。

func TestKeysBlobRoundTrip(t *testing.T) {
	rows := []byte("sk-AAAA1111@https://apihub.agnes-ai.cn\n# sk-BBBB2222@https://api.agnes-ai.cn\n")
	blob, err := SealKeysRows(rows)
	if err != nil {
		t.Fatal(err)
	}
	if blob == nil || blob.Format != KeysBlobFormat {
		t.Fatalf("blob 形态不符: %+v", blob)
	}
	back, err := blob.OpenKeysRows()
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(rows, back) {
		t.Fatalf("往返不一致：\n%s\n%s", rows, back)
	}
	// nil = 还没有 key，往返也应安静返回 nil
	if out, err := (*KeysBlob)(nil).OpenKeysRows(); err != nil || out != nil {
		t.Fatalf("nil blob 应返回 nil,nil，实际 %v,%v", out, err)
	}
}

// 变异验证（NFR-3.3）：把密文改一位必须解密失败，绝不静默给出半套数据。
func TestKeysBlobRejectsTampered(t *testing.T) {
	rows := []byte("sk-AAAA1111@https://apihub.agnes-ai.cn\n")
	blob, err := SealKeysRows(rows)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(blob)
	var bad KeysBlob
	if err := json.Unmarshal(raw, &bad); err != nil {
		t.Fatal(err)
	}
	// base64 数据尾部改一个字符
	b := []byte(bad.Data)
	if b[len(b)-1] == 'A' {
		b[len(b)-1] = 'B'
	} else {
		b[len(b)-1] = 'A'
	}
	bad.Data = string(b)
	if _, err := bad.OpenKeysRows(); err == nil {
		t.Fatal("篡改后的密文必须解密失败")
	}
	// 格式版本不认识也必须报错（而不是当明文用）
	wrong := &KeysBlob{Format: "enc-v9", Data: blob.Data}
	if _, err := wrong.OpenKeysRows(); err == nil {
		t.Fatal("未知密文格式必须报错")
	}
}

// 防君子底线：装了 key 的 config.json 序列化后扫不到 key 前缀明文。
func TestConfigNeverContainsPlaintextKeys(t *testing.T) {
	c := Default()
	blob, err := SealKeysRows([]byte("cpk-SECRET0000000000@https://api.agnes-ai.cn\nsk-SECRET1111111\n"))
	if err != nil {
		t.Fatal(err)
	}
	c.Keys = blob
	c.Notes = map[string]string{"x": "lyra 国际"}
	c.Orders = map[string][]string{"video": {"a", "b"}}
	out, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	for _, marker := range []string{"cpk-SECRET", "sk-SECRET"} {
		if bytes.Contains(out, []byte(marker)) {
			t.Fatalf("序列化结果出现 key 明文 %s：%s", marker, out)
		}
	}
	// 备注不是秘密，必须在（迁移后名字可见）
	if !strings.Contains(string(out), "lyra") {
		t.Fatal("notes 应明文保留")
	}
}

// v3 往返幂等：Load→改→Save→Load，orders/notes/keys 一个不少。
func TestConfigV3RoundTrip(t *testing.T) {
	dir := t.TempDir()
	c1 := Default()
	blob, err := SealKeysRows([]byte("sk-AAAA1111\n"))
	if err != nil {
		t.Fatal(err)
	}
	c1.Keys = blob
	c1.Orders = map[string][]string{"chat": {"a", "b"}}
	c1.Notes = map[string]string{"a": "lyra"}
	if err := Save(dir, c1); err != nil {
		t.Fatal(err)
	}
	c2, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	if c2.ConfigVersion != 3 || c2.Keys == nil || len(c2.Orders["chat"]) != 2 || c2.Notes["a"] != "lyra" {
		t.Fatalf("v3 往返丢字段：version=%d keys=%v orders=%v notes=%v",
			c2.ConfigVersion, c2.Keys, c2.Orders, c2.Notes)
	}
	rows, err := c2.Keys.OpenKeysRows()
	if err != nil || !bytes.Equal(rows, []byte("sk-AAAA1111\n")) {
		t.Fatalf("密文往返不一致：%q %v", rows, err)
	}
}
