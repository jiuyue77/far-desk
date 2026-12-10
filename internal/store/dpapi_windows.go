//go:build windows

package store

import (
	"encoding/base64"
	"errors"
	"runtime"
	"unsafe"

	"golang.org/x/sys/windows"
)

// DATA_BLOB（dpapi.h）
type dataBlob struct {
	cbData uint32
	pbData *byte
}

var (
	crypt32              = windows.NewLazySystemDLL("crypt32.dll")
	procCryptProtectData = crypt32.NewProc("CryptProtectData")
	procCryptUnprotect   = crypt32.NewProc("CryptUnprotectData")
	kernel32             = windows.NewLazySystemDLL("kernel32.dll")
	procLocalFree        = kernel32.NewProc("LocalFree")
)

const (
	cryptProtectUIForbidden = 0x1
	// cryptProtectLocalMachine 机器范围加密：任何本机账户（含 SYSTEM 服务）都能解密。
	cryptProtectLocalMachine = 0x4
)

func blobFromBytes(b []byte) dataBlob {
	if len(b) == 0 {
		return dataBlob{}
	}
	return dataBlob{cbData: uint32(len(b)), pbData: &b[0]}
}

// Protect 使用 DPAPI 加密明文，返回 base64 字符串。
func Protect(plain string) (string, error) { return protect(plain, cryptProtectUIForbidden) }

// ProtectMachine 使用机器范围 DPAPI 加密：SYSTEM 服务与其他本机账户都能解密，
// 供无人值守配置（配对密码）在服务与界面之间共享。
func ProtectMachine(plain string) (string, error) {
	return protect(plain, cryptProtectUIForbidden|cryptProtectLocalMachine)
}

func protect(plain string, flags uintptr) (string, error) {
	if plain == "" {
		return "", nil
	}
	in := blobFromBytes([]byte(plain))
	var out dataBlob
	ret, _, err := procCryptProtectData.Call(
		uintptr(unsafe.Pointer(&in)),
		0, 0, 0, 0,
		flags,
		uintptr(unsafe.Pointer(&out)),
	)
	runtime.KeepAlive(plain)
	if ret == 0 {
		return "", errors.New("CryptProtectData 失败: " + err.Error())
	}
	defer procLocalFree.Call(uintptr(unsafe.Pointer(out.pbData)))
	buf := unsafe.Slice(out.pbData, out.cbData)
	return base64.StdEncoding.EncodeToString(buf), nil
}

// Unprotect 解密 Protect 生成的 base64 字符串。
func Unprotect(encoded string) (string, error) {
	return unprotect(encoded, cryptProtectUIForbidden)
}

// UnprotectMachine 解密 ProtectMachine 生成的 base64 字符串。
func UnprotectMachine(encoded string) (string, error) {
	return unprotect(encoded, cryptProtectUIForbidden|cryptProtectLocalMachine)
}

func unprotect(encoded string, flags uintptr) (string, error) {
	if encoded == "" {
		return "", nil
	}
	raw, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return "", err
	}
	in := blobFromBytes(raw)
	var out dataBlob
	ret, _, callErr := procCryptUnprotect.Call(
		uintptr(unsafe.Pointer(&in)),
		0, 0, 0, 0,
		flags,
		uintptr(unsafe.Pointer(&out)),
	)
	runtime.KeepAlive(raw)
	if ret == 0 {
		return "", errors.New("CryptUnprotectData 失败: " + callErr.Error())
	}
	defer procLocalFree.Call(uintptr(unsafe.Pointer(out.pbData)))
	buf := unsafe.Slice(out.pbData, out.cbData)
	return string(buf), nil
}
