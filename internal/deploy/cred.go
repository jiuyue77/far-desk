//go:build windows

package deploy

import (
	"syscall"
	"unsafe"
)

var (
	modAdvapi32  = syscall.NewLazyDLL("advapi32.dll")
	procCredRead = modAdvapi32.NewProc("CredReadW")
	procCredFree = modAdvapi32.NewProc("CredFree")
)

// CREDENTIALW 对应 Win32 CREDENTIALW 结构（仅取用到的字段）。
type credentialW struct {
	Flags              uint32
	Type               uint32
	TargetName         *uint16
	Comment            *uint16
	LastWritten        syscall.Filetime
	CredentialBlobSize uint32
	CredentialBlob     *byte
	Persist            uint32
	AttributeCount     uint32
	Attributes         uintptr
	TargetAlias        *uint16
	UserName           *uint16
}

const (
	credTypeGeneric        = 1
	credTypeDomainPassword = 2
)

// SavedCredential 读取本机「凭据管理器」中保存的远程桌面凭据（目标 TERMSRV/<host>）。
//
// mstsc 勾选「记住我的凭据」后，密码由 DPAPI 加密保存在当前用户下；
// 这里以相同用户身份解出明文，用于免手输的自动部署。找不到时 ok 为 false。
func SavedCredential(host string) (user, password string, ok bool) {
	target, err := syscall.UTF16PtrFromString("TERMSRV/" + host)
	if err != nil {
		return "", "", false
	}
	for _, typ := range []uint32{credTypeDomainPassword, credTypeGeneric} {
		var p *credentialW
		ret, _, _ := procCredRead.Call(
			uintptr(unsafe.Pointer(target)),
			uintptr(typ),
			0,
			uintptr(unsafe.Pointer(&p)),
		)
		if ret == 0 || p == nil {
			continue
		}
		user, password = credentialOf(p)
		procCredFree.Call(uintptr(unsafe.Pointer(p)))
		if user != "" && password != "" {
			return user, password, true
		}
	}
	return "", "", false
}

// credentialOf 取出结构中的用户名与密码（密码为 UTF-16LE 明文）。
func credentialOf(p *credentialW) (user, password string) {
	if p.UserName != nil {
		user = syscall.UTF16ToString(unsafe.Slice(p.UserName, 1<<9))
	}
	if p.CredentialBlob != nil && p.CredentialBlobSize >= 2 {
		n := int(p.CredentialBlobSize) / 2
		password = syscall.UTF16ToString(unsafe.Slice((*uint16)(unsafe.Pointer(p.CredentialBlob)), n))
	}
	return user, password
}
