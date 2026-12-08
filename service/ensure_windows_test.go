package service_test

import (
	"context"
	"errors"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	localpipe "github.com/nmeilick/wisp/httpapi/local"
	"github.com/nmeilick/wisp/service"
)

// TestEnsureRefusesLowPipeAtOnce puts a pipe labelled below this process's integrity level at the realm's endpoint,
// as a sandboxed process that took the name would, and checks that Ensure fails at once instead of launching a
// manager and waiting out its timeout. (The ErrLowerManager case needs an elevated test account.)
func TestEnsureRefusesLowPipeAtOnce(t *testing.T) {
	dirs := service.RealmDirs{Dir: shortDir(t)}
	u, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	sid := u.User.Sid.String()
	sd, err := windows.SecurityDescriptorFromString("O:" + sid + "D:P(A;;GA;;;" + sid + ")S:(ML;;NW;;;LW)")
	if err != nil {
		t.Fatal(err)
	}
	path, _ := windows.UTF16PtrFromString(`\\.\pipe\` + dirs.Endpoint().Pipe)
	h, err := windows.CreateNamedPipe(path, windows.PIPE_ACCESS_DUPLEX|windows.FILE_FLAG_OVERLAPPED, 0, 1, 4096, 4096, 0,
		&windows.SecurityAttributes{Length: uint32(unsafe.Sizeof(windows.SecurityAttributes{})), SecurityDescriptor: sd})
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(h)

	began := time.Now()
	_, err = service.Ensure(context.Background(), service.EnsureConfig{
		Config:  service.Config{Realm: dirs},
		Timeout: 30 * time.Second,
		Launch: func(context.Context, service.RealmDirs) error {
			t.Error("Ensure launched a manager although one answered")
			return errors.New("no launch")
		},
	})
	if !errors.Is(err, localpipe.ErrLowPipe) {
		t.Fatalf("Ensure = %v, want localpipe.ErrLowPipe", err)
	}
	if d := time.Since(began); d > 10*time.Second {
		t.Errorf("Ensure took %v to refuse", d)
	}
}
