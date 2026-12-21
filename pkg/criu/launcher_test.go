package criu

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	criu_proto "buf.build/gen/go/cedana/criu/protocolbuffers/go/criu"
	"google.golang.org/protobuf/proto"
)

type stubSession struct {
	cmd       SwrkCommand
	waitReady func(context.Context) error
}

func (s *stubSession) Command() SwrkCommand                   { return s.cmd }
func (s *stubSession) OnStarted(context.Context, *os.Process) {}
func (s *stubSession) PrepareOpts(o *criu_proto.CriuOpts) (*criu_proto.CriuOpts, error) {
	return o, nil
}
func (s *stubSession) OnResponse(*criu_proto.CriuResp) (*RestoredProcess, error) { return nil, nil }
func (s *stubSession) Close()                                                    {}
func (s *stubSession) WaitReady(ctx context.Context) error {
	if s.waitReady != nil {
		return s.waitReady(ctx)
	}
	return nil
}

type stubLauncher struct {
	cmd       SwrkCommand
	waitReady func(context.Context) error
}

func (l *stubLauncher) Open(criu_proto.CriuReqType, int) (SwrkSession, error) {
	return &stubSession{cmd: l.cmd, waitReady: l.waitReady}, nil
}
func (l *stubLauncher) EntersNamespace(string) bool { return false }

func TestBuildSwrkCmdSetpgid(t *testing.T) {
	devNull, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer devNull.Close()

	c := MakeCriu()
	cmd, err := c.buildSwrkCmd(context.Background(), criu_proto.CriuReqType_DUMP, devNull, nil)
	if err != nil {
		t.Fatal(err)
	}
	if cmd.SysProcAttr == nil || cmd.SysProcAttr.Setpgid {
		t.Fatalf("default buildSwrkCmd Setpgid = %v, want false", cmd.SysProcAttr)
	}

	c.SetLauncher(&stubLauncher{cmd: SwrkCommand{
		Bin:          "/bin/true",
		Detached:     false,
		CustomCancel: true,
		Setpgid:      true,
	}})
	cmd, err = c.buildSwrkCmd(context.Background(), criu_proto.CriuReqType_DUMP, devNull, nil)
	if err != nil {
		t.Fatal(err)
	}
	if cmd.SysProcAttr == nil || !cmd.SysProcAttr.Setpgid || cmd.SysProcAttr.Pdeathsig == 0 {
		t.Fatalf("CustomCancel non-detached buildSwrkCmd SysProcAttr = %+v, want Setpgid=true and Pdeathsig!=0", cmd.SysProcAttr)
	}

	c.SetLauncher(&stubLauncher{cmd: SwrkCommand{
		Bin:      "/bin/true",
		Detached: true,
		Setpgid:  true,
	}})
	cmd, err = c.buildSwrkCmd(context.Background(), criu_proto.CriuReqType_RESTORE, devNull, nil)
	if err != nil {
		t.Fatal(err)
	}
	if cmd.SysProcAttr == nil || !cmd.SysProcAttr.Setpgid {
		t.Fatalf("buildSwrkCmd Setpgid = %v, want true", cmd.SysProcAttr)
	}
	if cmd.SysProcAttr.Pdeathsig != 0 {
		t.Fatalf("detached buildSwrkCmd Pdeathsig = %v, want 0", cmd.SysProcAttr.Pdeathsig)
	}
}

func TestWaitReadyFailurePreventsRPC(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "rpc-seen")
	// Script reads from fd 3 (swrk socket) and writes marker only if any bytes arrive.
	script := filepath.Join(t.TempDir(), "fake-swrk.sh")
	body := "#!/bin/sh\nif read -r -n 1 _ <&3 2>/dev/null; then echo rpc > \"" + marker + "\"; fi\nexit 0\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	c := MakeCriu()
	wantErr := errors.New("root shim did not ack")
	c.SetLauncher(&stubLauncher{
		cmd: SwrkCommand{Bin: script, Setpgid: true},
		waitReady: func(context.Context) error {
			return wantErr
		},
	})
	_, err := c.Dump(context.Background(), &criu_proto.CriuOpts{ImagesDir: proto.String(t.TempDir())}, nil)
	if !errors.Is(err, wantErr) {
		t.Fatalf("Dump err = %v, want %v", err, wantErr)
	}
	if _, statErr := os.Stat(marker); !os.IsNotExist(statErr) {
		t.Fatalf("expected 0 CRIU RPCs when WaitReady fails, but marker %s exists", marker)
	}
}
