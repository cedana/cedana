package manifest

// Signing a checkpoint that is written as streams (the image streamer's shards), which are
// never files this process can read back: each is hashed as it goes to storage and checked
// as it comes back, before any of it reaches the restore.
//
// The manifest is an ordinary one with STREAM_CHUNK_SIZE as its chunk size, so Verify (and
// `cedana checkpoint verify`) also accepts the streams as files in a directory.

import (
	"bytes"
	"crypto/sha512"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"sync"

	"github.com/cloudflare/circl/sign/mldsa/mldsa65"
)

// A stream is checked a chunk at a time, so a chunk is also what a reader holds back until it
// is known good
const STREAM_CHUNK_SIZE = 4 << 20

// StreamSigner collects the hashes of the streams of one checkpoint as they are written
type StreamSigner struct {
	name string
	pk   *mldsa65.PublicKey
	sk   *mldsa65.PrivateKey

	sync.Mutex
	files map[string]File
	open  int
}

// NewStreamSigner takes the checkpoint's name and the private key at keyPath
func NewStreamSigner(name, keyPath string) (*StreamSigner, error) {
	pk, sk, err := loadPrivateKey(keyPath)
	if err != nil {
		return nil, err
	}
	return &StreamSigner{name: name, pk: pk, sk: sk, files: map[string]File{}}, nil
}

// Writer returns a writer to w that records what is written as the stream name. The stream
// is in the manifest once the writer is closed.
func (s *StreamSigner) Writer(name string, w io.WriteCloser) io.WriteCloser {
	s.Lock()
	defer s.Unlock()
	s.open++
	return &signedStream{signer: s, name: name, to: w, hash: sha512.New()}
}

// Sign returns the contents of MANIFEST_FILE and SIGNATURE_FILE for the streams written,
// which must all be closed.
func (s *StreamSigner) Sign() (data, sigData []byte, err error) {
	s.Lock()
	defer s.Unlock()
	if s.open != 0 || len(s.files) == 0 {
		return nil, nil, fmt.Errorf("cannot sign the checkpoint: %d of its streams are still open, %d are written", s.open, len(s.files))
	}
	return seal(Manifest{Name: s.name, ChunkSize: STREAM_CHUNK_SIZE, Files: s.files}, s.pk, s.sk)
}

type signedStream struct {
	signer  *StreamSigner
	name    string
	to      io.WriteCloser
	hash    hash.Hash
	inChunk int64
	file    File
	failed  bool
	closed  bool
}

func (w *signedStream) Write(p []byte) (n int, err error) {
	for len(p) > 0 {
		part := p[:min(int64(len(p)), STREAM_CHUNK_SIZE-w.inChunk)]
		written, err := w.to.Write(part)
		w.hash.Write(part[:written])
		w.inChunk += int64(written)
		w.file.Size += int64(written)
		n += written
		if err != nil {
			w.failed = true
			return n, err
		}
		if w.inChunk == STREAM_CHUNK_SIZE {
			w.endChunk()
		}
		p = p[written:]
	}
	return n, nil
}

func (w *signedStream) endChunk() {
	w.file.Chunks = append(w.file.Chunks, hex.EncodeToString(w.hash.Sum(nil)))
	w.hash.Reset()
	w.inChunk = 0
}

func (w *signedStream) Close() error {
	err := w.to.Close()
	if w.closed {
		return err
	}
	w.closed = true
	if w.inChunk > 0 {
		w.endChunk()
	}
	w.signer.Lock()
	defer w.signer.Unlock()
	w.signer.open--
	// Storage may finish a write on Close: a stream that failed is not in the manifest,
	// and the checkpoint is then not signed at all
	if err == nil && !w.failed {
		w.signer.files[w.name] = w.file
	}
	return err
}

// StreamVerifier checks the streams of one checkpoint against its signed manifest as they
// are read
type StreamVerifier struct {
	Manifest *Manifest

	sync.Mutex
	done map[string]bool
}

// VerifyStreams takes the contents of a checkpoint's MANIFEST_FILE and SIGNATURE_FILE, which
// must be signed by one of the keys at trustedPath, and the names of the streams that the
// checkpoint is about to be read from, which must be the ones that were signed.
func VerifyStreams(data, sigData []byte, trustedPath string, names []string) (*StreamVerifier, error) {
	manifest, err := open(data, sigData, trustedPath)
	if err != nil {
		return nil, err
	}
	if manifest.ChunkSize != STREAM_CHUNK_SIZE {
		return nil, errors.New("checkpoint manifest is not one of streams")
	}
	seen := map[string]bool{}
	for _, name := range names {
		if _, ok := manifest.Files[name]; !ok || seen[name] {
			return nil, fmt.Errorf("checkpoint file %s was added after it was signed", name)
		}
		seen[name] = true
	}
	for name := range manifest.Files {
		if !seen[name] {
			return nil, fmt.Errorf("checkpoint file %s is missing", name)
		}
	}
	return &StreamVerifier{Manifest: manifest, done: map[string]bool{}}, nil
}

// Reader returns a reader of the stream name from r that gives out nothing it has not
// checked: it fails on the first chunk that differs from the manifest, and at the end of a
// stream that is shorter or longer than the one signed.
func (v *StreamVerifier) Reader(name string, r io.ReadCloser) (io.ReadCloser, error) {
	file, ok := v.Manifest.Files[name]
	if !ok {
		return nil, fmt.Errorf("checkpoint file %s was added after it was signed", name)
	}
	return &verifiedStream{verifier: v, name: name, from: r, file: file}, nil
}

// Complete fails unless every stream was read to its end
func (v *StreamVerifier) Complete() error {
	v.Lock()
	defer v.Unlock()
	for name := range v.Manifest.Files {
		if !v.done[name] {
			return fmt.Errorf("checkpoint file %s was not read to its end", name)
		}
	}
	return nil
}

type verifiedStream struct {
	verifier *StreamVerifier
	name     string
	from     io.ReadCloser
	file     File
	chunk    int   // the next to read
	read     int64 // of the stream, in whole chunks
	buf      []byte
	ready    []byte // checked, not yet given out
	err      error
}

func (r *verifiedStream) Read(p []byte) (int, error) {
	for len(r.ready) == 0 {
		if r.err != nil {
			return 0, r.err
		}
		r.err = r.next()
	}
	n := copy(p, r.ready)
	r.ready = r.ready[n:]
	return n, nil
}

// next reads and checks one chunk, or finds the stream at its signed end
func (r *verifiedStream) next() error {
	modified := fmt.Errorf("checkpoint file %s was modified after it was signed", r.name)
	if r.buf == nil {
		r.buf = make([]byte, STREAM_CHUNK_SIZE)
	}
	want := min(int64(STREAM_CHUNK_SIZE), r.file.Size-r.read)
	if r.chunk == len(r.file.Chunks) || want <= 0 {
		// Nothing may follow what was signed
		if n, _ := io.ReadFull(r.from, r.buf[:1]); n != 0 || r.read != r.file.Size || r.chunk != len(r.file.Chunks) {
			return modified
		}
		r.verifier.Lock()
		r.verifier.done[r.name] = true
		r.verifier.Unlock()
		return io.EOF
	}
	if _, err := io.ReadFull(r.from, r.buf[:want]); err != nil {
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			return modified
		}
		return err
	}
	sum := sha512.Sum512(r.buf[:want])
	signed, err := hex.DecodeString(r.file.Chunks[r.chunk])
	if err != nil || !bytes.Equal(sum[:], signed) {
		return modified
	}
	r.ready = r.buf[:want]
	r.read += want
	r.chunk++
	return nil
}

func (r *verifiedStream) Close() error { return r.from.Close() }
