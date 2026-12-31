package audit

import (
	"io/fs"
	"os"

	"golang.org/x/sys/windows"
)

func privateAuditFile(info fs.FileInfo) bool { return info.Mode().IsRegular() }

func privateAuditHandle(file *os.File) bool {
	var info windows.ByHandleFileInformation
	return windows.GetFileInformationByHandle(windows.Handle(file.Fd()), &info) == nil && info.NumberOfLinks == 1
}
