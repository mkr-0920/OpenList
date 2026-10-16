package quark

import (
	"crypto/md5"
	"encoding/base64"
	"encoding/hex"
	"strings"
	"testing"
)

func TestDecodeQuarkMd5(t *testing.T) {
	sum := md5.Sum([]byte("hello openlist"))
	wantHex := hex.EncodeToString(sum[:])

	// 20 字节(SHA1 长度)的 base64，长度不符应被拒绝
	b64Sha1 := base64.StdEncoding.EncodeToString(make([]byte, 20))

	tests := []struct {
		name string
		in   string
		want string
	}{
		{"hex 形态", wantHex, wantHex},
		{"hex 大写", strings.ToUpper(wantHex), wantHex},
		{"base64 标准带padding", base64.StdEncoding.EncodeToString(sum[:]), wantHex},
		{"base64 标准无padding", base64.RawStdEncoding.EncodeToString(sum[:]), wantHex},
		{"base64url 带padding", base64.URLEncoding.EncodeToString(sum[:]), wantHex},
		{"base64url 无padding", base64.RawURLEncoding.EncodeToString(sum[:]), wantHex},
		{"首尾空白", "  " + base64.StdEncoding.EncodeToString(sum[:]) + "  ", wantHex},
		{"空串", "", ""},
		{"乱码", "not-a-hash", ""},
		{"base64 但长度不符", b64Sha1, ""},
	}
	for _, tt := range tests {
		if got := decodeQuarkMd5(tt.in); got != tt.want {
			t.Errorf("%s: decodeQuarkMd5(%q) = %q, want %q", tt.name, tt.in, got, tt.want)
		}
	}
}
