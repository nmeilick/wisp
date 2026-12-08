package persist_test

import (
	"bufio"
	"fmt"
	"os"
	"testing"

	"github.com/nmeilick/wisp"
	"github.com/nmeilick/wisp/internal/testproc"
)

const roleEnv = "WISP_PERSIST_TEST_ROLE"

func TestMain(m *testing.M) {
	if wisp.Main() {
		return
	}
	switch os.Getenv(roleEnv) {
	case "":
		os.Exit(testproc.Main(m))
	case "exit":
		fmt.Print("first run\r\n")
	case "wait":
		fmt.Print("second run\r\n")
		_, _ = bufio.NewReader(os.Stdin).ReadString('\n')
	}
}
