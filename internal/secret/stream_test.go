package secret_test

import (
	"bytes"
	"errors"
	"io"
	"slices"
	"testing"

	"bento/internal/secret"
)

func seal(t *testing.T, key, purpose string, data []byte) []byte {
	t.Helper()
	var out bytes.Buffer
	w, err := secret.Seal(&out, key, purpose)
	if err == nil {
		_, err = io.Copy(w, bytes.NewReader(data))
	}
	if err = errors.Join(err, w.Close()); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

func unseal(key, purpose string, sealed []byte) ([]byte, error) {
	r, err := secret.Unseal(bytes.NewReader(sealed), key, purpose)
	if err != nil {
		return nil, err
	}
	return io.ReadAll(r)
}

func TestASealedStreamOpensOnlyUnchangedAndForItsPurpose(t *testing.T) {
	const piece, overhead, head = 64 << 10, 16, 33
	for _, size := range []int{0, 1, piece - 1, piece, piece + 1, 3 * piece, 3*piece + 5} {
		data := bytes.Repeat([]byte("customer "), size/9+1)[:size]
		sealed := seal(t, "key", "a", data)
		if got, err := unseal("key", "a", sealed); err != nil || !bytes.Equal(got, data) {
			t.Fatalf("%d bytes: got %d, %v", size, len(got), err)
		}
		if bytes.Contains(sealed, []byte("customer")) {
			t.Errorf("%d bytes: the data is readable", size)
		}
		if bytes.Equal(sealed, seal(t, "key", "a", data)) {
			t.Errorf("%d bytes: two copies look the same", size)
		}
		bad := map[string][]byte{"empty": nil, "longer": append(slices.Clone(sealed), 0), "shorter": sealed[:len(sealed)-1]}
		for _, at := range []int{0, 1, head, len(sealed) - 1} {
			changed := slices.Clone(sealed)
			changed[at] ^= 1
			bad["changed at "+string(rune('0'+at%10))] = changed
		}
		if size > piece {
			bad["without the last piece"] = sealed[:head+piece+overhead]
		}
		if size == 3*piece {
			full := piece + overhead
			swapped := slices.Clone(sealed)
			copy(swapped[head:], sealed[head+full:head+2*full])
			copy(swapped[head+full:], sealed[head:head+full])
			bad["pieces swapped"] = swapped
		}
		for what, raw := range bad {
			if _, err := unseal("key", "a", raw); !errors.Is(err, secret.ErrSealed) {
				t.Errorf("%d bytes, %s: %v", size, what, err)
			}
		}
		for _, other := range [][2]string{{"other", "a"}, {"key", "b"}} {
			if _, err := unseal(other[0], other[1], sealed); !errors.Is(err, secret.ErrSealed) {
				t.Errorf("%d bytes opened with %v: %v", size, other, err)
			}
		}
	}
}
