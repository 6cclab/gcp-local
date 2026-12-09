package aws

import (
	"net"
	"strconv"
	"testing"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/ses"
)

func TestStartSMTPTakesTheNextFreePort(t *testing.T) {
	busy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer busy.Close()
	taken := busy.Addr().(*net.TCPAddr).Port

	mail := ses.Open(t.TempDir(), nil)
	defer mail.Close()
	cfg := awslocal.DefaultConfig()
	cfg.Listen, cfg.SMTPPort = "127.0.0.1", taken
	addr, err := startSMTP(cfg, mail)
	if err != nil {
		t.Fatal(err)
	}
	_, port, _ := net.SplitHostPort(addr)
	if got, _ := strconv.Atoi(port); got <= taken || got > taken+smtpTries {
		t.Errorf("port %s is not one of the %d after the busy port %d", port, smtpTries, taken)
	}
	if mail.SMTPAddr() != addr {
		t.Errorf("service listens on %q, want %q", mail.SMTPAddr(), addr)
	}
}

func TestStartSMTPCanBeTurnedOff(t *testing.T) {
	mail := ses.Open(t.TempDir(), nil)
	defer mail.Close()
	cfg := awslocal.DefaultConfig()
	cfg.SMTPPort = -1
	if addr, err := startSMTP(cfg, mail); addr != "" || err != nil || mail.SMTPAddr() != "" {
		t.Errorf("startSMTP with smtp_port -1 = %q, %v; the service listens on %q", addr, err, mail.SMTPAddr())
	}
}
