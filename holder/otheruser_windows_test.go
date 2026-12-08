package holder_test

import (
	"context"
	"errors"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/nmeilick/wisp/holder"
)

// Holders refuse pipe clients of other users. Testing it needs a second account with a password to start a client
// as that user, which the test VM does not have; the same-user check runs on every connection of the other tests.
func TestRendezvousRefusesOtherUsers(t *testing.T) {
	t.Skip("needs a second Windows account with a password; the test VM has one account")
}

// A manager refuses a holder pipe labelled below its own integrity level: a low-integrity process of the same user
// that took a holder's name cannot pose as the holder.
func TestRendezvousRefusesLowIntegrityPipe(t *testing.T) {
	rv := holder.Rendezvous{Dir: t.TempDir()}
	id := newID(t)
	u, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	sid := u.User.Sid.String()
	sd, err := windows.SecurityDescriptorFromString("O:" + sid + "D:P(A;;GA;;;" + sid + ")S:(ML;;NW;;;S-1-16-4096)")
	if err != nil {
		t.Fatal(err)
	}
	sa := &windows.SecurityAttributes{Length: uint32(unsafe.Sizeof(windows.SecurityAttributes{})), SecurityDescriptor: sd}
	name, _ := windows.UTF16PtrFromString(rv.Path(id))
	h, err := windows.CreateNamedPipe(name, windows.PIPE_ACCESS_DUPLEX|windows.FILE_FLAG_FIRST_PIPE_INSTANCE,
		windows.PIPE_TYPE_BYTE|windows.PIPE_WAIT|windows.PIPE_REJECT_REMOTE_CLIENTS, 1, 4096, 4096, 0, sa)
	if err != nil {
		t.Fatalf("creating the low pipe: %v", err)
	}
	defer windows.CloseHandle(h)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	c, err := rv.Dial(ctx, id)
	if err == nil {
		c.Close()
		t.Fatal("the manager accepted a holder pipe labelled low")
	}
	if !errors.Is(err, holder.ErrPeer) {
		t.Fatalf("dial: %v, want ErrPeer", err)
	}
}
