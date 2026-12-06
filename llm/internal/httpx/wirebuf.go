package httpx

import (
	"bytes"
	"encoding/json"
	"io"
	"reflect"
	"sync"
	"sync/atomic"
)

const (
	// MaxPooledWireBytes caps pooled request buffers so outlier multimodal
	// payloads do not pin large backing arrays in sync.Pool.
	MaxPooledWireBytes = 16 << 20
	// MaxPooledFragments caps pooled [][]byte fragment slices.
	MaxPooledFragments = 8192
)

// WireEncoder writes a request body's JSON representation directly into dst.
// Concrete request wrappers implement this to splice cached message fragments
// without duplicating outer-struct serialization.
type WireEncoder interface {
	EncodeWire(dst *bytes.Buffer) error
}

var (
	wireBufferPool = sync.Pool{
		New: func() any {
			return new(bytes.Buffer)
		},
	}
	fragmentSlicePool = sync.Pool{
		New: func() any {
			s := make([][]byte, 0, 64)
			return &s
		},
	}
)

// GetWireBuffer returns a reset pooled buffer grown to at least hint bytes.
func GetWireBuffer(hint int) *bytes.Buffer {
	buf := wireBufferPool.Get().(*bytes.Buffer)
	buf.Reset()
	if hint > 0 && buf.Cap() < hint {
		buf.Grow(hint)
	}
	return buf
}

// PutWireBuffer returns buf to the pool if its capacity stays within the cap.
func PutWireBuffer(buf *bytes.Buffer) {
	if buf == nil || buf.Cap() > MaxPooledWireBytes {
		return
	}
	buf.Reset()
	wireBufferPool.Put(buf)
}

// GetFragmentSlice borrows a reset [][]byte slice with capacity at least n.
func GetFragmentSlice(n int) (*[][]byte, [][]byte) {
	ptr := fragmentSlicePool.Get().(*[][]byte)
	s := (*ptr)[:0]
	if cap(s) < n {
		newCap := max(n, cap(s)*2)
		s = make([][]byte, 0, newCap)
	}
	return ptr, s
}

// PutFragmentSlice clears references and returns a borrowed fragment slice.
func PutFragmentSlice(ptr *[][]byte, s [][]byte) {
	if ptr == nil {
		return
	}
	clear(s)
	if cap(s) > MaxPooledFragments {
		return
	}
	*ptr = s[:0]
	fragmentSlicePool.Put(ptr)
}

// EncodeRequestBody encodes body into a pooled buffer, delegating to
// WireEncoder when implemented and falling back to standard encoding/json
// otherwise. Callers own the returned buffer and must release it via
// PutWireBuffer or NewPooledPayload.
func EncodeRequestBody(body any) (*bytes.Buffer, error) {
	buf := GetWireBuffer(0)
	if body == nil {
		buf.WriteString("null")
		return buf, nil
	}
	if v := reflect.ValueOf(body); v.Kind() == reflect.Pointer && v.IsNil() {
		buf.WriteString("null")
		return buf, nil
	}
	if enc, ok := body.(WireEncoder); ok {
		if err := enc.EncodeWire(buf); err != nil {
			PutWireBuffer(buf)
			return nil, err
		}
		return buf, nil
	}
	if err := json.NewEncoder(buf).Encode(body); err != nil {
		PutWireBuffer(buf)
		return nil, err
	}
	if b := buf.Bytes(); len(b) > 0 && b[len(b)-1] == '\n' {
		buf.Truncate(len(b) - 1)
	}
	return buf, nil
}

// PooledPayload coordinates returning a pooled wire buffer only after both the
// caller's HTTP response lifecycle and every Transport request-body Close have
// finished, matching net/http.RoundTripper's asynchronous body-close contract.
type PooledPayload struct {
	buf  *bytes.Buffer
	data []byte
	refs atomic.Int32
}

// NewPooledPayload takes ownership of buf with an initial reference count of 1.
func NewPooledPayload(buf *bytes.Buffer) *PooledPayload {
	p := &PooledPayload{
		buf:  buf,
		data: buf.Bytes(),
	}
	p.refs.Store(1)
	return p
}

// Bytes returns the immutable encoded payload slice while a reference is held.
func (p *PooledPayload) Bytes() []byte {
	return p.data
}

// Release drops one reference and returns the underlying buffer when the count
// reaches zero.
func (p *PooledPayload) Release() {
	if p.refs.Add(-1) == 0 {
		buf := p.buf
		p.buf = nil
		p.data = nil
		PutWireBuffer(buf)
	}
}

// NewBody returns an io.ReadCloser over the payload holding its own reference.
func (p *PooledPayload) NewBody() io.ReadCloser {
	p.refs.Add(1)
	r := &pooledBodyReader{payload: p}
	r.reader.Reset(p.data)
	return r
}

// pooledBodyReader reads a pooled payload. A Transport may call Close from
// another goroutine while a Read is in flight, so mu keeps a Read from
// touching the buffer once Close has given up its reference. There is no
// WriteTo: it would hold mu across a network write.
type pooledBodyReader struct {
	payload *PooledPayload
	mu      sync.Mutex
	reader  bytes.Reader
	closed  bool
}

func (r *pooledBodyReader) Read(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.reader.Read(p)
}

func (r *pooledBodyReader) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.closed {
		r.closed = true
		r.reader.Reset(nil)
		r.payload.Release()
	}
	return nil
}
