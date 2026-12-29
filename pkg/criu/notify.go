package criu

import (
	"context"

	"buf.build/gen/go/cedana/criu/protocolbuffers/go/criu"
)

// Notify interface
type Notify interface {
	Initialize(ctx context.Context, criuPid int32) error
	InitializeDump(ctx context.Context, opts *criu.CriuOpts) error
	InitializeRestore(ctx context.Context, opts *criu.CriuOpts) error
	FinalizeDump(ctx context.Context, opts *criu.CriuOpts, err error) error
	FinalizeRestore(ctx context.Context, opts *criu.CriuOpts, err error) error
	PreDump(ctx context.Context, opts *criu.CriuOpts) error
	PostDump(ctx context.Context, opts *criu.CriuOpts) error
	PreRestore(ctx context.Context, opts *criu.CriuOpts) error
	PostRestore(ctx context.Context, pid int32) error
	NetworkLock(ctx context.Context) error
	NetworkUnlock(ctx context.Context) error
	SetupNamespaces(ctx context.Context, pid int32) error
	PostSetupNamespaces(ctx context.Context) error
	SkipNamespaces(ctx context.Context, pid int32) error
	PreResume(ctx context.Context) error
	PostResume(ctx context.Context) error
	OrphanPtsMaster(ctx context.Context, fd int32) error
	QueryExtFiles(ctx context.Context) ([]string, error) // return external file keys after CRIU has seized the process tree.
}
