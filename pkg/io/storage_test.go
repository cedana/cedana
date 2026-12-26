package io

import (
	"context"
	"io"
	"testing"
)

type nopFile struct{}

func (nopFile) Write(p []byte) (int, error) { return len(p), nil }
func (nopFile) Close() error                { return nil }

// A storage that stores nothing, and reports one metric of its own.
type nopStorage struct{ Storage }

func (nopStorage) Create(context.Context, string) (io.WriteCloser, error) { return nopFile{}, nil }
func (nopStorage) Metrics(context.Context) map[string]float64 {
	return map[string]float64{"nop.files": 1}
}

func TestMeasured(t *testing.T) {
	ctx := context.Background()
	m := Measure(nopStorage{})
	if got := m.Report(ctx, 7); got[MetricBytesWritten] != 7 || got["nop.files"] != 1 || len(got) != 2 {
		t.Errorf("a dump written in place is its stored size: %v", got)
	}
	f, _ := m.Create(ctx, "x")
	f.Write([]byte("hello"))
	f.Close()
	if got := m.Report(ctx, 7); got[MetricBytesWritten] != 5 || len(got) != 3 {
		t.Errorf("a dump written through the storage is what was written: %v", got)
	}
}
