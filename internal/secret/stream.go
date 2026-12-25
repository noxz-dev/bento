package secret

import (
	"bufio"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"io"
)

// A sealed stream protects what is too large for the store and lies in the
// bucket: whoever can read the bucket learns only its size, and whoever can
// write to it cannot change, shorten, or swap it. It is a version, a random salt
// and pieces of AES-256-GCM. The nonce of a piece is its number and whether it
// is the last one, and salt and purpose go into the key.

const (
	streamVersion = 1
	streamSalt    = 32
	streamPiece   = 64 << 10
)

// ErrSealed means that a stream is not what was sealed for this purpose.
var ErrSealed = errors.New("the encrypted data is damaged, incomplete or belongs to something else")

func streamCipher(key, purpose string, salt []byte) (cipher.AEAD, error) {
	derived, err := hkdf.Key(sha256.New, []byte(key), salt, "bento sealed stream: "+purpose, keySize)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(derived)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

func pieceNonce(number uint64, last bool) []byte {
	nonce := binary.BigEndian.AppendUint64(make([]byte, 0, 12), number)
	if last {
		return append(nonce, 0, 0, 0, 1)
	}
	return append(nonce, 0, 0, 0, 0)
}

type sealer struct {
	w      io.Writer
	aead   cipher.AEAD
	piece  []byte
	number uint64
}

// Seal encrypts what is written to it. key is a generated secret and purpose
// says what the data is. Only Close completes the stream; it does not close w.
func Seal(w io.Writer, key, purpose string) (io.WriteCloser, error) {
	salt := make([]byte, streamSalt)
	rand.Read(salt)
	aead, err := streamCipher(key, purpose, salt)
	if err != nil {
		return nil, err
	}
	if _, err := w.Write(append([]byte{streamVersion}, salt...)); err != nil {
		return nil, err
	}
	return &sealer{w: w, aead: aead, piece: make([]byte, 0, streamPiece)}, nil
}

func (s *sealer) Write(p []byte) (n int, err error) {
	for len(p) > 0 {
		if len(s.piece) == streamPiece { // not the last one, as there is more
			if err := s.flush(false); err != nil {
				return n, err
			}
		}
		took := min(streamPiece-len(s.piece), len(p))
		s.piece = append(s.piece, p[:took]...)
		n, p = n+took, p[took:]
	}
	return n, nil
}

func (s *sealer) flush(last bool) error {
	_, err := s.w.Write(s.aead.Seal(nil, pieceNonce(s.number, last), s.piece, nil))
	s.number++
	s.piece = s.piece[:0]
	return err
}

func (s *sealer) Close() error { return s.flush(true) }

type opener struct {
	r      *bufio.Reader
	aead   cipher.AEAD
	buffer []byte
	plain  []byte
	number uint64
	err    error
}

// Unseal decrypts a stream made by Seal. It returns only bytes that it has
// checked, and io.EOF only at the real end.
func Unseal(r io.Reader, key, purpose string) (io.Reader, error) {
	head := make([]byte, 1+streamSalt)
	if _, err := io.ReadFull(r, head); errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || err == nil && head[0] != streamVersion {
		return nil, ErrSealed
	} else if err != nil {
		return nil, err
	}
	aead, err := streamCipher(key, purpose, head[1:])
	if err != nil {
		return nil, err
	}
	return &opener{r: bufio.NewReader(r), aead: aead, buffer: make([]byte, streamPiece+aead.Overhead())}, nil
}

func (o *opener) Read(p []byte) (int, error) {
	for len(o.plain) == 0 {
		if o.err != nil {
			return 0, o.err
		}
		o.next()
	}
	n := copy(p, o.plain)
	o.plain = o.plain[n:]
	return n, nil
}

func (o *opener) next() {
	n, err := io.ReadFull(o.r, o.buffer)
	last := errors.Is(err, io.ErrUnexpectedEOF)
	if err == nil {
		_, err = o.r.Peek(1)
		last = errors.Is(err, io.EOF)
	}
	switch {
	case errors.Is(err, io.EOF) && !last:
		o.err = ErrSealed // it ended without a last piece
		return
	case err != nil && !last:
		o.err = err
		return
	}
	plain, err := o.aead.Open(o.buffer[:0], pieceNonce(o.number, last), o.buffer[:n], nil)
	if err != nil {
		o.err = ErrSealed
		return
	}
	o.number++
	o.plain = plain
	if last {
		o.err = io.EOF
	}
}
