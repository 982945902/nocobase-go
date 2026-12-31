package cliclient

import (
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	credentialAPI = windows.NewLazySystemDLL("advapi32.dll")
	credRead      = credentialAPI.NewProc("CredReadW")
	credWrite     = credentialAPI.NewProc("CredWriteW")
	credDelete    = credentialAPI.NewProc("CredDeleteW")
	credFree      = credentialAPI.NewProc("CredFree")
)

type windowsCredential struct {
	flags, kind         uint32
	target, comment     *uint16
	written             windows.Filetime
	size                uint32
	blob                *byte
	persist, attributes uint32
	attributeList       uintptr
	alias, user         *uint16
}

func windowsSecret(service, account, value string, remove bool) string {
	target, err := windows.UTF16PtrFromString(service + ":" + account)
	if err != nil {
		return ""
	}
	const generic = 1
	if remove {
		credDelete.Call(uintptr(unsafe.Pointer(target)), generic, 0)
		return ""
	}
	if value != "" {
		user, err := windows.UTF16PtrFromString(account)
		if err != nil {
			return ""
		}
		credential := windowsCredential{kind: generic, target: target, size: uint32(len(value)), blob: unsafe.StringData(value), persist: 2, user: user}
		if ok, _, _ := credWrite.Call(uintptr(unsafe.Pointer(&credential)), 0); ok == 0 {
			return ""
		}
		return value
	}
	var credential *windowsCredential
	if ok, _, _ := credRead.Call(uintptr(unsafe.Pointer(target)), generic, 0, uintptr(unsafe.Pointer(&credential))); ok == 0 || credential == nil {
		return ""
	}
	defer credFree.Call(uintptr(unsafe.Pointer(credential)))
	return string(unsafe.Slice(credential.blob, credential.size))
}
