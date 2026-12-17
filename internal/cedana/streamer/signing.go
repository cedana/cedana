package streamer

// Signing of streamed checkpoints (see manifest.StreamSigner): the shards are hashed as they
// go to storage, and checked against the signed manifest as they come back.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"regexp"

	cedana_io "github.com/cedana/cedana/pkg/io"
	"github.com/cedana/cedana/pkg/manifest"
)

// The most that is read of a manifest or signature from storage, as for one on disk
const maxSignedFile = 64 << 20

// signedStorage records every file created through it with the signer
type signedStorage struct {
	cedana_io.Storage
	signer *manifest.StreamSigner
}

func (s signedStorage) Create(ctx context.Context, path string) (io.WriteCloser, error) {
	file, err := s.Storage.Create(ctx, path)
	if err != nil {
		return nil, err
	}
	return s.signer.Writer(filepath.Base(path), file), nil
}

// writeSignature writes the manifest of the shards written through the signer, and its
// signature, beside them in dir. All of them must be closed.
func writeSignature(ctx context.Context, storage cedana_io.Storage, dir string, signer *manifest.StreamSigner) error {
	data, sigData, err := signer.Sign()
	if err != nil {
		return err
	}
	for name, content := range map[string][]byte{manifest.MANIFEST_FILE: data, manifest.SIGNATURE_FILE: sigData} {
		file, err := storage.Create(ctx, dir+"/"+name)
		if err != nil {
			return fmt.Errorf("failed to sign checkpoint: %w", err)
		}
		_, err = file.Write(content)
		// Remote storage finishes the upload on Close
		if err = errors.Join(err, file.Close()); err != nil {
			return fmt.Errorf("failed to sign checkpoint: %w", err)
		}
	}
	return nil
}

// verifiedStorage gives out of a shard only what matches the signed manifest
type verifiedStorage struct {
	cedana_io.Storage
	verifier *manifest.StreamVerifier
}

func (s verifiedStorage) Open(ctx context.Context, path string) (io.ReadCloser, error) {
	file, err := s.Storage.Open(ctx, path)
	if err != nil {
		return nil, err
	}
	verified, err := s.verifier.Reader(filepath.Base(path), file)
	if err != nil {
		file.Close()
		return nil, err
	}
	return verified, nil
}

// verify reads the manifest and signature of the streamed checkpoint in dir, and returns a
// storage that reads its shards checked against them. It fails if the checkpoint is not
// signed by a key at trustedKeys, or its shards are not the ones that were signed.
func verify(ctx context.Context, storage cedana_io.Storage, dir, trustedKeys string) (*verifiedStorage, error) {
	read := func(name string) ([]byte, error) {
		file, err := storage.Open(ctx, dir+"/"+name)
		if err != nil {
			return nil, err
		}
		defer file.Close()
		data, err := io.ReadAll(io.LimitReader(file, maxSignedFile+1))
		if err == nil && len(data) > maxSignedFile {
			err = fmt.Errorf("%s is larger than %d bytes", name, maxSignedFile)
		}
		return data, err
	}
	data, err := read(manifest.MANIFEST_FILE)
	if err != nil {
		return nil, fmt.Errorf("checkpoint has no manifest: %w", err)
	}
	sigData, err := read(manifest.SIGNATURE_FILE)
	if err != nil {
		return nil, fmt.Errorf("checkpoint has no signature: %w", err)
	}

	entries, err := storage.ReadDir(ctx, dir)
	if err != nil {
		return nil, err
	}
	shards := []string{}
	for _, entry := range entries {
		if name := filepath.Base(entry); regexp.MustCompile(IMG_FILE_PATTERN).MatchString(name) {
			shards = append(shards, name)
		}
	}
	verifier, err := manifest.VerifyStreams(data, sigData, trustedKeys, shards)
	if err != nil {
		return nil, err
	}
	return &verifiedStorage{storage, verifier}, nil
}
