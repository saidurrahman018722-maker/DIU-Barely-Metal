package httpapi

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"net"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

const (
	idleReadTimeout  = 60 * time.Second
	reqReadTimeout   = 30 * time.Second
	respWriteTimeout = 30 * time.Second

	readerBufSize    = 8 * 1024
	smallBodyBufSize = 8 * 1024
	largeBodyBufSize = 264 * 1024
	respScratchSize  = 8 * 1024
	maxReqLineSize   = 8 * 1024
	maxHeaderCount   = 64
	maxHeaderBytes   = 16 * 1024
	maxDrainBytes    = 1 << 20 // 1 MiB
	maxFileNameBuf   = 512
)

var (
	errLineTooLong  = errors.New("http1: line too long")
	errBadRequest   = errors.New("http1: bad request")
	errShutdownWait = errors.New("http1: shutdown timed out")

	healthOKKeepAlive = []byte("HTTP/1.1 200 OK\r\nContent-Type: text/plain\r\nContent-Length: 2\r\nConnection: keep-alive\r\n\r\nOK")
	healthOKClose     = []byte("HTTP/1.1 200 OK\r\nContent-Type: text/plain\r\nContent-Length: 2\r\nConnection: close\r\n\r\nOK")
	continue100Bytes  = []byte("HTTP/1.1 100 Continue\r\n\r\n")
	badRequestClose   = []byte("HTTP/1.1 400 Bad Request\r\nContent-Length: 0\r\nConnection: close\r\n\r\n")
)

var (
	readerPool = sync.Pool{
		New: func() any {
			return bufio.NewReaderSize(nil, readerBufSize)
		},
	}
	largeBodyPool = sync.Pool{
		New: func() any {
			b := make([]byte, largeBodyBufSize)
			return &b
		},
	}
)

// RouteBodyLimitFunc returns the maximum allowed request body size in bytes
// for the given HTTP method and request path.
type RouteBodyLimitFunc func(method, path []byte) int

// Request holds parsed HTTP/1.x request fields backed by per-connection buffers.
// Slices are valid only for the duration of the handler call.
type Request struct {
	Method       []byte
	Path         []byte
	RawQuery     []byte
	Body         []byte
	FileName     []byte // trimmed X-File-Name header value if present
	HasFileName  bool
	DupFileName  bool // true if multiple X-File-Name headers appeared
	BodyTooLarge bool // true if body exceeded RouteBodyLimit
	KeepAlive    bool
}

// ResponseWriter writes HTTP/1.1 responses directly to the connection with
// minimal allocations and zero-copy body writes via net.Buffers (writev).
type ResponseWriter struct {
	conn      net.Conn
	respBuf   []byte
	hdrBuf    [192]byte
	keepAlive bool
	wroteHdr  bool
}

// RespBuf returns a reusable empty-len scratch slice for building response payloads.
func (w *ResponseWriter) RespBuf() []byte {
	return w.respBuf[:0]
}

// WriteHealthOK writes a prebuilt static HTTP/1.1 200 OK text/plain "OK" response
// with zero allocations.
func (w *ResponseWriter) WriteHealthOK() error {
	w.wroteHdr = true
	if w.keepAlive {
		return writeAll(w.conn, healthOKKeepAlive)
	}
	return writeAll(w.conn, healthOKClose)
}

// WritePlain writes an HTTP/1.1 text/plain response.
func (w *ResponseWriter) WritePlain(status int, body []byte) error {
	return w.writeResponse(status, "text/plain", body)
}

// WriteJSON writes an HTTP/1.1 application/json response.
func (w *ResponseWriter) WriteJSON(status int, body []byte) error {
	return w.writeResponse(status, "application/json", body)
}

// WriteStatusOnly writes an HTTP/1.1 response with Content-Length: 0 and no body.
func (w *ResponseWriter) WriteStatusOnly(status int) error {
	return w.writeResponse(status, "", nil)
}

// WriteOctetStream writes an HTTP/1.1 application/octet-stream response using
// net.Buffers (writev) to avoid copying the body bytes.
func (w *ResponseWriter) WriteOctetStream(status int, body []byte) error {
	return w.writeResponse(status, "application/octet-stream", body)
}

func (w *ResponseWriter) writeResponse(status int, contentType string, body []byte) error {
	w.wroteHdr = true
	hdr := w.hdrBuf[:0]
	hdr = append(hdr, "HTTP/1.1 "...)
	hdr = strconv.AppendInt(hdr, int64(status), 10)
	hdr = append(hdr, ' ')
	hdr = append(hdr, statusText(status)...)
	hdr = append(hdr, "\r\n"...)
	if contentType != "" {
		hdr = append(hdr, "Content-Type: "...)
		hdr = append(hdr, contentType...)
		hdr = append(hdr, "\r\n"...)
	}
	hdr = append(hdr, "Content-Length: "...)
	hdr = strconv.AppendInt(hdr, int64(len(body)), 10)
	if w.keepAlive {
		hdr = append(hdr, "\r\nConnection: keep-alive\r\n\r\n"...)
	} else {
		hdr = append(hdr, "\r\nConnection: close\r\n\r\n"...)
	}

	if len(body) == 0 {
		return writeAll(w.conn, hdr)
	}
	return writeBuffersAll(w.conn, hdr, body)
}

func writeAll(conn net.Conn, b []byte) error {
	for len(b) > 0 {
		n, err := conn.Write(b)
		if err != nil {
			return err
		}
		if n == 0 {
			return io.ErrShortWrite
		}
		b = b[n:]
	}
	return nil
}

func writeBuffersAll(conn net.Conn, hdr, body []byte) error {
	bufs := net.Buffers{hdr, body}
	for len(bufs) > 0 {
		n, err := bufs.WriteTo(conn)
		if err != nil {
			return err
		}
		if n == 0 {
			return io.ErrShortWrite
		}
	}
	return nil
}

func statusText(code int) string {
	switch code {
	case 200:
		return "OK"
	case 201:
		return "Created"
	case 400:
		return "Bad Request"
	case 404:
		return "Not Found"
	case 405:
		return "Method Not Allowed"
	case 409:
		return "Conflict"
	case 413:
		return "Payload Too Large"
	case 500:
		return "Internal Server Error"
	case 503:
		return "Service Unavailable"
	default:
		return "Status"
	}
}

type connEntry struct {
	conn   net.Conn
	active atomic.Bool
}

// HTTP1Server is a lightweight, zero-dependency HTTP/1.1 server optimized for
// low-allocation request handling and keep-alive connection reuse.
type HTTP1Server struct {
	bodyLimit RouteBodyLimitFunc
	handler   func(*Request, *ResponseWriter) error

	shuttingDown atomic.Bool
	mu           sync.Mutex
	ln           net.Listener
	conns        map[*connEntry]struct{}
	wg           sync.WaitGroup
}

// NewHTTP1Server creates a new HTTP1Server with the given per-route body limit
// resolver and request handler.
func NewHTTP1Server(bodyLimit RouteBodyLimitFunc, handler func(*Request, *ResponseWriter) error) *HTTP1Server {
	return &HTTP1Server{
		bodyLimit: bodyLimit,
		handler:   handler,
		conns:     make(map[*connEntry]struct{}),
	}
}

// ListenAndServe listens on the TCP network address addr and serves HTTP/1.1 requests.
func (s *HTTP1Server) ListenAndServe(addr string) error {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	return s.Serve(ln)
}

// Serve accepts incoming connections on ln and serves HTTP/1.1 requests until
// Shutdown is called or ln encounters a fatal error.
func (s *HTTP1Server) Serve(ln net.Listener) error {
	s.mu.Lock()
	if s.shuttingDown.Load() {
		s.mu.Unlock()
		_ = ln.Close()
		return nil
	}
	s.ln = ln
	s.mu.Unlock()

	var tempDelay time.Duration
	for {
		conn, err := ln.Accept()
		if err != nil {
			if s.shuttingDown.Load() {
				return nil
			}
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				if tempDelay == 0 {
					tempDelay = 5 * time.Millisecond
				} else {
					tempDelay *= 2
				}
				if tempDelay > 100*time.Millisecond {
					tempDelay = 100 * time.Millisecond
				}
				time.Sleep(tempDelay)
				continue
			}
			return err
		}
		tempDelay = 0

		entry := &connEntry{conn: conn}
		s.mu.Lock()
		if s.shuttingDown.Load() {
			s.mu.Unlock()
			_ = conn.Close()
			return nil
		}
		s.conns[entry] = struct{}{}
		s.wg.Add(1)
		s.mu.Unlock()

		go s.serveConn(entry)
	}
}

// Shutdown gracefully stops accepting new connections, wakes idle keep-alive
// connections immediately, and waits up to timeout for in-flight requests to
// finish before forcing remaining sockets closed.
func (s *HTTP1Server) Shutdown(timeout time.Duration) error {
	s.shuttingDown.Store(true)

	s.mu.Lock()
	ln := s.ln
	s.ln = nil
	now := time.Unix(1, 0)
	for entry := range s.conns {
		if !entry.active.Load() {
			_ = entry.conn.SetReadDeadline(now)
		}
	}
	s.mu.Unlock()

	if ln != nil {
		_ = ln.Close()
	}

	done := make(chan struct{})
	go func() {
		s.wg.Wait()
		close(done)
	}()

	if timeout <= 0 {
		s.forceCloseAll()
		<-done
		return nil
	}

	timer := time.NewTimer(timeout)
	defer timer.Stop()

	select {
	case <-done:
		return nil
	case <-timer.C:
		s.forceCloseAll()
		<-done
		return errShutdownWait
	}
}

func (s *HTTP1Server) forceCloseAll() {
	s.mu.Lock()
	for entry := range s.conns {
		_ = entry.conn.Close()
	}
	s.mu.Unlock()
}

func (s *HTTP1Server) unregisterConn(entry *connEntry) {
	s.mu.Lock()
	delete(s.conns, entry)
	s.mu.Unlock()
	_ = entry.conn.Close()
	s.wg.Done()
}

func (s *HTTP1Server) serveConn(entry *connEntry) {
	defer s.unregisterConn(entry)

	conn := entry.conn
	if tcpConn, ok := conn.(*net.TCPConn); ok {
		_ = tcpConn.SetNoDelay(true)
		_ = tcpConn.SetKeepAlive(true)
	}

	br := readerPool.Get().(*bufio.Reader)
	br.Reset(conn)
	defer func() {
		br.Reset(nil)
		readerPool.Put(br)
	}()

	var (
		reqLineBuf  [maxReqLineSize]byte
		fileNameBuf [maxFileNameBuf]byte
		smallBody   [smallBodyBufSize]byte
		req         Request
		rw          = ResponseWriter{
			conn:    conn,
			respBuf: make([]byte, 0, respScratchSize),
		}
	)

	for {
		if s.shuttingDown.Load() {
			return
		}
		_ = conn.SetReadDeadline(time.Now().Add(idleReadTimeout))
		entry.active.Store(false)
		if s.shuttingDown.Load() {
			return
		}

		if _, err := br.Peek(1); err != nil {
			return
		}

		entry.active.Store(true)
		_ = conn.SetReadDeadline(time.Now().Add(reqReadTimeout))

		// Reset per-request state.
		req = Request{}
		rw.wroteHdr = false
		rw.respBuf = rw.respBuf[:0]

		// 1. Read and parse request line.
		rawLine, err := readLine(br)
		if err != nil {
			if errors.Is(err, errLineTooLong) || errors.Is(err, errBadRequest) {
				_ = conn.SetWriteDeadline(time.Now().Add(respWriteTimeout))
				_ = writeAll(conn, badRequestClose)
			}
			return
		}
		if len(rawLine) > len(reqLineBuf) {
			_ = conn.SetWriteDeadline(time.Now().Add(respWriteTimeout))
			_ = writeAll(conn, badRequestClose)
			return
		}
		nLine := copy(reqLineBuf[:], rawLine)
		line := reqLineBuf[:nLine]

		if err := parseRequestLine(line, &req); err != nil {
			_ = conn.SetWriteDeadline(time.Now().Add(respWriteTimeout))
			_ = writeAll(conn, badRequestClose)
			return
		}

		// 2. Parse headers.
		var (
			headerCount      int
			totalHeaderBytes int
			hasContentLength bool
			contentLen       int
			isChunked        bool
			connClose        bool
			connKeepAlive    bool
			expectContinue   bool
		)

		headerBad := false
		for {
			hLine, hErr := readLine(br)
			if hErr != nil {
				if errors.Is(hErr, errLineTooLong) || errors.Is(hErr, errBadRequest) {
					headerBad = true
					break
				}
				return
			}
			totalHeaderBytes += len(hLine) + 2
			if len(hLine) == 0 {
				break
			}
			headerCount++
			if headerCount > maxHeaderCount || totalHeaderBytes > maxHeaderBytes {
				headerBad = true
				break
			}

			colon := bytes.IndexByte(hLine, ':')
			if colon <= 0 {
				headerBad = true
				break
			}
			name := hLine[:colon]
			if bytes.IndexByte(name, ' ') >= 0 || bytes.IndexByte(name, '\t') >= 0 {
				headerBad = true
				break
			}
			val := trimOWS(hLine[colon+1:])

			switch {
			case equalFoldASCII(name, "content-length"):
				cl, ok := parseContentLength(val)
				if !ok {
					headerBad = true
					break
				}
				if hasContentLength && cl != contentLen {
					headerBad = true
					break
				}
				hasContentLength = true
				contentLen = cl

			case equalFoldASCII(name, "transfer-encoding"):
				if hasTokenCI(val, "chunked") {
					isChunked = true
				}

			case equalFoldASCII(name, "connection"):
				if hasTokenCI(val, "close") {
					connClose = true
				}
				if hasTokenCI(val, "keep-alive") {
					connKeepAlive = true
				}

			case equalFoldASCII(name, "expect"):
				if equalFoldASCII(val, "100-continue") {
					expectContinue = true
				}

			case equalFoldASCII(name, "x-file-name"):
				if req.HasFileName {
					req.DupFileName = true
				} else {
					req.HasFileName = true
					fn := copy(fileNameBuf[:], val)
					req.FileName = fileNameBuf[:fn]
				}
			}
			if headerBad {
				break
			}
		}

		if headerBad || (hasContentLength && isChunked) {
			_ = conn.SetWriteDeadline(time.Now().Add(respWriteTimeout))
			_ = writeAll(conn, badRequestClose)
			return
		}

		// Finalize keep-alive decision from Connection header.
		if connClose {
			req.KeepAlive = false
		} else if connKeepAlive {
			req.KeepAlive = true
		}

		// 3. Determine route body limit and read body.
		limit := 0
		if s.bodyLimit != nil {
			limit = s.bodyLimit(req.Method, req.Path)
		}
		if limit < 0 {
			limit = 0
		}

		var rentedBuf *[]byte
		releaseRented := func() {
			if rentedBuf != nil {
				if cap(*rentedBuf) == largeBodyBufSize {
					largeBodyPool.Put(rentedBuf)
				}
				rentedBuf = nil
			}
		}

		if isChunked {
			if expectContinue {
				_ = conn.SetWriteDeadline(time.Now().Add(respWriteTimeout))
				if err := writeAll(conn, continue100Bytes); err != nil {
					releaseRented()
					return
				}
			}
			var bodyBuf []byte
			if limit > len(smallBody) {
				rentedBuf = largeBodyPool.Get().(*[]byte)
				bodyBuf = (*rentedBuf)[:0]
			} else {
				bodyBuf = smallBody[:0]
			}
			decoded, tooLarge, cErr := readChunkedBody(br, bodyBuf, limit)
			if cErr != nil {
				releaseRented()
				if errors.Is(cErr, errBadRequest) || errors.Is(cErr, errLineTooLong) {
					_ = conn.SetWriteDeadline(time.Now().Add(respWriteTimeout))
					_ = writeAll(conn, badRequestClose)
				}
				return
			}
			if tooLarge {
				req.BodyTooLarge = true
				req.KeepAlive = false
				req.Body = nil
			} else {
				req.Body = decoded
			}
		} else if hasContentLength && contentLen > 0 {
			if contentLen > limit {
				req.BodyTooLarge = true
				if expectContinue {
					// Do NOT send 100 Continue; close connection after handler returns 413.
					req.KeepAlive = false
				} else if contentLen <= maxDrainBytes {
					// Drain body so keep-alive stream remains synchronized.
					if _, err := io.CopyN(io.Discard, br, int64(contentLen)); err != nil {
						releaseRented()
						return
					}
				} else {
					// Body > 1 MiB: do not drain; close connection after handler returns 413.
					req.KeepAlive = false
				}
			} else {
				if expectContinue {
					_ = conn.SetWriteDeadline(time.Now().Add(respWriteTimeout))
					if err := writeAll(conn, continue100Bytes); err != nil {
						releaseRented()
						return
					}
				}
				var bodyBuf []byte
				switch {
				case contentLen <= len(smallBody):
					bodyBuf = smallBody[:contentLen]
				case contentLen <= largeBodyBufSize:
					rentedBuf = largeBodyPool.Get().(*[]byte)
					bodyBuf = (*rentedBuf)[:contentLen]
				default:
					bodyBuf = make([]byte, contentLen)
				}
				if _, err := io.ReadFull(br, bodyBuf); err != nil {
					releaseRented()
					return
				}
				req.Body = bodyBuf
			}
		}

		// 4. Invoke handler.
		if s.shuttingDown.Load() {
			req.KeepAlive = false
		}
		rw.keepAlive = req.KeepAlive

		_ = conn.SetWriteDeadline(time.Now().Add(respWriteTimeout))
		handlerErr := s.handler(&req, &rw)
		releaseRented()

		if handlerErr != nil || !rw.keepAlive || s.shuttingDown.Load() {
			return
		}
	}
}

func readLine(br *bufio.Reader) ([]byte, error) {
	line, err := br.ReadSlice('\n')
	if err != nil {
		if errors.Is(err, bufio.ErrBufferFull) {
			return nil, errLineTooLong
		}
		return nil, err
	}
	// Strip trailing \n and optional preceding \r.
	n := len(line)
	if n > 0 && line[n-1] == '\n' {
		n--
	}
	if n > 0 && line[n-1] == '\r' {
		n--
	}
	line = line[:n]
	// Reject bare CR inside a line.
	if bytes.IndexByte(line, '\r') >= 0 {
		return nil, errBadRequest
	}
	return line, nil
}

func parseRequestLine(line []byte, req *Request) error {
	sp1 := bytes.IndexByte(line, ' ')
	if sp1 <= 0 {
		return errBadRequest
	}
	method := line[:sp1]
	for _, c := range method {
		if c <= ' ' || c >= 0x7f {
			return errBadRequest
		}
	}

	rest := line[sp1+1:]
	sp2 := bytes.IndexByte(rest, ' ')
	if sp2 <= 0 {
		return errBadRequest
	}
	target := rest[:sp2]
	version := rest[sp2+1:]

	switch {
	case bytes.Equal(version, []byte("HTTP/1.1")):
		req.KeepAlive = true
	case bytes.Equal(version, []byte("HTTP/1.0")):
		req.KeepAlive = false
	default:
		return errBadRequest
	}

	// Strip http:// or https:// scheme + authority if present.
	if len(target) >= 7 && equalFoldASCII(target[:7], "http://") {
		target = stripAuthority(target[7:])
	} else if len(target) >= 8 && equalFoldASCII(target[:8], "https://") {
		target = stripAuthority(target[8:])
	}

	if len(target) == 0 {
		return errBadRequest
	}

	if q := bytes.IndexByte(target, '?'); q >= 0 {
		req.Path = target[:q]
		req.RawQuery = target[q+1:]
		if len(req.Path) == 0 {
			req.Path = []byte("/")
		}
	} else {
		req.Path = target
		req.RawQuery = nil
	}

	if len(req.Path) == 0 || (req.Path[0] != '/' && !(len(req.Path) == 1 && req.Path[0] == '*')) {
		return errBadRequest
	}

	req.Method = method
	return nil
}

func stripAuthority(afterScheme []byte) []byte {
	slash := bytes.IndexByte(afterScheme, '/')
	q := bytes.IndexByte(afterScheme, '?')
	if slash >= 0 && (q < 0 || slash < q) {
		return afterScheme[slash:]
	}
	if q >= 0 {
		return afterScheme[q:]
	}
	return []byte("/")
}

func readChunkedBody(br *bufio.Reader, dst []byte, limit int) ([]byte, bool, error) {
	for {
		line, err := readLine(br)
		if err != nil {
			return nil, false, err
		}
		if semi := bytes.IndexByte(line, ';'); semi >= 0 {
			line = line[:semi]
		}
		line = trimOWS(line)
		chunkSize, ok := parseHexSize(line)
		if !ok {
			return nil, false, errBadRequest
		}

		if chunkSize == 0 {
			// Consume optional trailer headers until empty line.
			trailerCount := 0
			trailerBytes := 0
			for {
				tLine, tErr := readLine(br)
				if tErr != nil {
					return nil, false, tErr
				}
				if len(tLine) == 0 {
					return dst, false, nil
				}
				trailerCount++
				trailerBytes += len(tLine) + 2
				if trailerCount > maxHeaderCount || trailerBytes > maxHeaderBytes {
					return nil, false, errBadRequest
				}
			}
		}

		if chunkSize > limit || len(dst) > limit-chunkSize {
			return nil, true, nil
		}

		oldLen := len(dst)
		newLen := oldLen + chunkSize
		if cap(dst) < newLen {
			newCap := cap(dst) * 2
			if newCap < newLen {
				newCap = newLen
			}
			if newCap > limit {
				newCap = limit
			}
			grown := make([]byte, newLen, newCap)
			copy(grown, dst)
			dst = grown
		} else {
			dst = dst[:newLen]
		}

		if _, err := io.ReadFull(br, dst[oldLen:newLen]); err != nil {
			return nil, false, err
		}

		// Consume CRLF after chunk payload.
		crlf, err := readLine(br)
		if err != nil {
			return nil, false, err
		}
		if len(crlf) != 0 {
			return nil, false, errBadRequest
		}
	}
}

func trimOWS(b []byte) []byte {
	start := 0
	for start < len(b) && (b[start] == ' ' || b[start] == '\t') {
		start++
	}
	end := len(b)
	for end > start && (b[end-1] == ' ' || b[end-1] == '\t') {
		end--
	}
	return b[start:end]
}

// equalFoldASCII reports whether b equals lower (which must be all lowercase ASCII).
func equalFoldASCII(b []byte, lower string) bool {
	if len(b) != len(lower) {
		return false
	}
	for i := 0; i < len(b); i++ {
		c := b[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		if c != lower[i] {
			return false
		}
	}
	return true
}

func hasTokenCI(val []byte, lowerToken string) bool {
	for len(val) > 0 {
		var part []byte
		if comma := bytes.IndexByte(val, ','); comma >= 0 {
			part = val[:comma]
			val = val[comma+1:]
		} else {
			part = val
			val = nil
		}
		if equalFoldASCII(trimOWS(part), lowerToken) {
			return true
		}
	}
	return false
}

func parseContentLength(b []byte) (int, bool) {
	if len(b) == 0 {
		return 0, false
	}
	const maxInt = int(^uint(0) >> 1)
	var n int
	for _, c := range b {
		if c < '0' || c > '9' {
			return 0, false
		}
		d := int(c - '0')
		if n > (maxInt-d)/10 {
			return 0, false
		}
		n = n*10 + d
	}
	return n, true
}

func parseHexSize(b []byte) (int, bool) {
	if len(b) == 0 {
		return 0, false
	}
	const maxInt = int(^uint(0) >> 1)
	var n int
	for _, c := range b {
		var d int
		switch {
		case c >= '0' && c <= '9':
			d = int(c - '0')
		case c >= 'a' && c <= 'f':
			d = int(c-'a') + 10
		case c >= 'A' && c <= 'F':
			d = int(c-'A') + 10
		default:
			return 0, false
		}
		if n > (maxInt-d)/16 {
			return 0, false
		}
		n = n*16 + d
	}
	return n, true
}
