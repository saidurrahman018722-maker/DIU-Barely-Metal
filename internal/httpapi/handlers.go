package httpapi

import (
	"bytes"
	"errors"
	"math"
	"net"
	"strconv"
	"sync/atomic"
	"time"

	"barelymetal/internal/files"
	"barelymetal/internal/model"
	"barelymetal/internal/search"
	"barelymetal/internal/store"
	"barelymetal/internal/validate"
)

const (
	defaultTextLimit = 20    // GOLDEN-SERVER SYNC
	requireTextLimit = false // GOLDEN-SERVER SYNC

	flushBodyLimit = 4096
)

var (
	methodGET  = []byte("GET")
	methodPOST = []byte("POST")
	methodPUT  = []byte("PUT")

	pathHealth     = []byte("/health")
	pathUsers      = []byte("/users")
	prefixUsers    = []byte("/users/")
	prefixSignedSq = []byte("signed-sqrt/")
	suffixScore    = []byte("/score")
	pathSearchText = []byte("/search/text")
	pathSearchQry  = []byte("/search/query")
	prefixFiles    = []byte("/files/")
	pathFlush      = []byte("/flush")
	prefixSaltEq   = []byte("salt=")

	bodyNotReady        = []byte("not ready")
	bodyFlushed         = []byte(`{"flushed": true}`)
	respBadRequest       = []byte(`{"error":"bad request"}`)
	respNotFound         = []byte(`{"error":"not found"}`)
	respMethodNotAllowed = []byte(`{"error":"method not allowed"}`)
	respConflict         = []byte(`{"error":"conflict"}`)
	respPayloadTooLarge  = []byte(`{"error":"payload too large"}`)
	respInternal         = []byte(`{"error":"internal server error"}`)
)

// Server wires the HTTP/1.1 transport to the user store, full-text search
// engine, dynamic query engine, and packed binary file store.
type Server struct {
	httpSrv *HTTP1Server
	store   *store.Store
	fts     *search.FTSEngine
	qe      *search.QueryEngine
	files   *files.PackStore
	ready   atomic.Bool
}

// NewServer constructs a Server with all 10 Barely Metal routes wired.
func NewServer(st *store.Store, fts *search.FTSEngine, qe *search.QueryEngine, fs *files.PackStore) *Server {
	s := &Server{
		store: st,
		fts:   fts,
		qe:    qe,
		files: fs,
	}
	s.httpSrv = NewHTTP1Server(routeBodyLimit, s.handleRequest)
	return s
}

// SetReady marks the server ready (or not ready) for GET /health.
func (s *Server) SetReady(ready bool) {
	s.ready.Store(ready)
}

// Serve accepts incoming connections on ln.
func (s *Server) Serve(ln net.Listener) error {
	return s.httpSrv.Serve(ln)
}

// ListenAndServe listens on addr and serves HTTP/1.1 requests.
func (s *Server) ListenAndServe(addr string) error {
	return s.httpSrv.ListenAndServe(addr)
}

// Shutdown gracefully drains connections up to timeout.
func (s *Server) Shutdown(timeout time.Duration) error {
	return s.httpSrv.Shutdown(timeout)
}

func routeBodyLimit(method, path []byte) int {
	if bytes.Equal(method, methodPOST) {
		if bytes.Equal(path, pathUsers) {
			return validate.MaxUserBodyBytes
		}
		if bytes.Equal(path, pathFlush) {
			return flushBodyLimit
		}
		return 0
	}
	if bytes.Equal(method, methodPUT) && bytes.HasPrefix(path, prefixFiles) {
		return validate.MaxFileBytes
	}
	return 0
}

func (s *Server) handleRequest(req *Request, w *ResponseWriter) error {
	path := req.Path

	switch {
	case bytes.Equal(path, pathHealth):
		return s.handleHealth(req, w)
	case bytes.Equal(path, pathUsers):
		return s.handleCreateUser(req, w)
	case bytes.HasPrefix(path, prefixUsers):
		return s.handleUsersSubroute(req, w, path[len(prefixUsers):])
	case bytes.Equal(path, pathSearchText):
		return s.handleSearchText(req, w)
	case bytes.Equal(path, pathSearchQry):
		return s.handleSearchQuery(req, w)
	case bytes.HasPrefix(path, prefixFiles):
		return s.handleFiles(req, w, path[len(prefixFiles):])
	case bytes.Equal(path, pathFlush):
		return s.handleFlush(req, w)
	default:
		return w.WriteJSON(404, respNotFound)
	}
}

func (s *Server) handleHealth(req *Request, w *ResponseWriter) error {
	if !bytes.Equal(req.Method, methodGET) {
		return w.WriteJSON(405, respMethodNotAllowed)
	}
	if !s.ready.Load() {
		return w.WritePlain(503, bodyNotReady)
	}
	return w.WriteHealthOK()
}

func (s *Server) handleCreateUser(req *Request, w *ResponseWriter) error {
	if !bytes.Equal(req.Method, methodPOST) {
		return w.WriteJSON(405, respMethodNotAllowed)
	}
	if req.BodyTooLarge || len(req.Body) > validate.MaxUserBodyBytes {
		return w.WriteJSON(413, respPayloadTooLarge)
	}
	if len(req.RawQuery) != 0 {
		return w.WriteJSON(400, respBadRequest)
	}

	u := model.AcquireUserRaw()
	defer model.ReleaseUserRaw(u)

	if err := validate.ParseAndValidateUserJSON(req.Body, u); err != nil {
		if errors.Is(err, validate.ErrBodyTooLarge) {
			return w.WriteJSON(413, respPayloadTooLarge)
		}
		return w.WriteJSON(400, respBadRequest)
	}

	if err := s.store.InsertUser(u); err != nil {
		if errors.Is(err, store.ErrDuplicate) {
			return w.WriteJSON(409, respConflict)
		}
		if errors.Is(err, store.ErrInvalidID) {
			return w.WriteJSON(400, respBadRequest)
		}
		return w.WriteJSON(500, respInternal)
	}

	buf := w.RespBuf()[:0]
	buf = append(buf, `{"id":`...)
	buf = strconv.AppendUint(buf, uint64(u.ID), 10)
	buf = append(buf, '}')
	return w.WriteJSON(201, buf)
}

func (s *Server) handleUsersSubroute(req *Request, w *ResponseWriter, rest []byte) error {
	if bytes.HasPrefix(rest, prefixSignedSq) {
		return s.handleSignedSqrt(req, w, rest[len(prefixSignedSq):])
	}

	slash := bytes.IndexByte(rest, '/')
	if slash >= 0 {
		if bytes.Equal(rest[slash:], suffixScore) {
			return s.handleUserScore(req, w, rest[:slash])
		}
		return w.WriteJSON(404, respNotFound)
	}

	return s.handleGetUser(req, w, rest)
}

func (s *Server) handleGetUser(req *Request, w *ResponseWriter, idSeg []byte) error {
	if !bytes.Equal(req.Method, methodGET) {
		return w.WriteJSON(405, respMethodNotAllowed)
	}
	if len(req.RawQuery) != 0 {
		return w.WriteJSON(400, respBadRequest)
	}

	id, ok := search.ParseStrictQueryUint64(idSeg, validate.MinUserID, validate.MaxUserID)
	if !ok {
		return w.WriteJSON(400, respBadRequest)
	}

	out, found, err := s.store.GetUserJSONByID(uint32(id), w.RespBuf()[:0])
	if err != nil {
		return w.WriteJSON(500, respInternal)
	}
	if !found {
		return w.WriteJSON(404, respNotFound)
	}
	return w.WriteJSON(200, out)
}

func (s *Server) handleSignedSqrt(req *Request, w *ResponseWriter, tail []byte) error {
	if !bytes.Equal(req.Method, methodGET) {
		return w.WriteJSON(405, respMethodNotAllowed)
	}
	if len(req.RawQuery) != 0 {
		return w.WriteJSON(400, respBadRequest)
	}

	slash := bytes.IndexByte(tail, '/')
	if slash <= 0 || slash == len(tail)-1 {
		return w.WriteJSON(400, respBadRequest)
	}
	from, ok1 := search.ParseStrictQueryUint64(tail[:slash], 0, 999_999)
	to, ok2 := search.ParseStrictQueryUint64(tail[slash+1:], 0, 999_999)
	if !ok1 || !ok2 {
		return w.WriteJSON(400, respBadRequest)
	}

	val, err := s.store.SignedSqrtRange(uint32(from), uint32(to))
	if err != nil {
		if errors.Is(err, store.ErrInvalidRange) {
			return w.WriteJSON(400, respBadRequest)
		}
		return w.WriteJSON(500, respInternal)
	}

	buf := w.RespBuf()[:0]
	buf = append(buf, `{"value":"`...)
	buf = append(buf, val...)
	buf = append(buf, `"}`...)
	return w.WriteJSON(200, buf)
}

func (s *Server) handleUserScore(req *Request, w *ResponseWriter, idSeg []byte) error {
	if !bytes.Equal(req.Method, methodGET) {
		return w.WriteJSON(405, respMethodNotAllowed)
	}

	id, ok := search.ParseStrictQueryUint64(idSeg, validate.MinUserID, validate.MaxUserID)
	if !ok {
		return w.WriteJSON(400, respBadRequest)
	}

	// Strictly require exact single parameter salt=<uint64> (no &, no extra/duplicate params).
	if len(req.RawQuery) <= len(prefixSaltEq) || !bytes.Equal(req.RawQuery[:len(prefixSaltEq)], prefixSaltEq) {
		return w.WriteJSON(400, respBadRequest)
	}
	salt, ok := search.ParseStrictQueryUint64(req.RawQuery[len(prefixSaltEq):], 0, math.MaxUint64)
	if !ok {
		return w.WriteJSON(400, respBadRequest)
	}

	score, found := s.store.ComputeUserScore(uint32(id), salt)
	if !found {
		return w.WriteJSON(404, respNotFound)
	}

	buf := w.RespBuf()[:0]
	buf = append(buf, `{"score":`...)
	buf = strconv.AppendUint(buf, uint64(score), 10)
	buf = append(buf, '}')
	return w.WriteJSON(200, buf)
}

func (s *Server) handleSearchText(req *Request, w *ResponseWriter) error {
	if !bytes.Equal(req.Method, methodGET) {
		return w.WriteJSON(405, respMethodNotAllowed)
	}
	if len(req.RawQuery) == 0 {
		return w.WriteJSON(400, respBadRequest)
	}

	var (
		hasQ     bool
		hasLimit bool
		hasFuzzy bool
		qBytes   []byte
		limit    = defaultTextLimit
		fuzzy    = 0

		keyScratch [32]byte
		qScratch   [512]byte
		valScratch [32]byte
	)

	raw := req.RawQuery
	start := 0
	for {
		end := start
		for end < len(raw) && raw[end] != '&' {
			end++
		}
		seg := raw[start:end]
		if len(seg) == 0 {
			return w.WriteJSON(400, respBadRequest)
		}

		eq := bytes.IndexByte(seg, '=')
		if eq <= 0 {
			return w.WriteJSON(400, respBadRequest)
		}

		key, ok := decodeQueryComponent(seg[:eq], keyScratch[:0])
		if !ok {
			return w.WriteJSON(400, respBadRequest)
		}

		switch string(key) {
		case "q":
			if hasQ {
				return w.WriteJSON(400, respBadRequest)
			}
			val, ok := decodeQueryComponent(seg[eq+1:], qScratch[:0])
			if !ok {
				return w.WriteJSON(400, respBadRequest)
			}
			if _, ok := validate.IsValidUTF8NoControl(val); !ok {
				return w.WriteJSON(400, respBadRequest)
			}
			hasQ = true
			qBytes = val

		case "limit":
			if hasLimit {
				return w.WriteJSON(400, respBadRequest)
			}
			val, ok := decodeQueryComponent(seg[eq+1:], valScratch[:0])
			if !ok {
				return w.WriteJSON(400, respBadRequest)
			}
			if _, ok := validate.IsValidUTF8NoControl(val); !ok {
				return w.WriteJSON(400, respBadRequest)
			}
			v, ok := search.ParseStrictQueryUint64(val, search.MinTextLimit, search.MaxTextLimit)
			if !ok {
				return w.WriteJSON(400, respBadRequest)
			}
			hasLimit = true
			limit = int(v)

		case "fuzzy":
			if hasFuzzy {
				return w.WriteJSON(400, respBadRequest)
			}
			val, ok := decodeQueryComponent(seg[eq+1:], valScratch[:0])
			if !ok {
				return w.WriteJSON(400, respBadRequest)
			}
			if _, ok := validate.IsValidUTF8NoControl(val); !ok {
				return w.WriteJSON(400, respBadRequest)
			}
			if len(val) != 1 || val[0] < '0' || val[0] > '2' {
				return w.WriteJSON(400, respBadRequest)
			}
			hasFuzzy = true
			fuzzy = int(val[0] - '0')

		default:
			return w.WriteJSON(400, respBadRequest)
		}

		if end == len(raw) {
			break
		}
		start = end + 1
	}

	if !hasQ {
		return w.WriteJSON(400, respBadRequest)
	}
	if requireTextLimit && !hasLimit {
		return w.WriteJSON(400, respBadRequest)
	}

	res, err := s.fts.SearchText(qBytes, limit, fuzzy)
	if err != nil {
		if errors.Is(err, search.ErrNoQueryTokens) ||
			errors.Is(err, search.ErrInvalidFuzzy) ||
			errors.Is(err, search.ErrInvalidLimit) {
			return w.WriteJSON(400, respBadRequest)
		}
		return w.WriteJSON(500, respInternal)
	}

	out := search.AppendTextSearchResultJSON(w.RespBuf()[:0], &res)
	return w.WriteJSON(200, out)
}

func (s *Server) handleSearchQuery(req *Request, w *ResponseWriter) error {
	if !bytes.Equal(req.Method, methodGET) {
		return w.WriteJSON(405, respMethodNotAllowed)
	}

	res, err := s.qe.ExecuteRaw(req.RawQuery)
	if err != nil {
		if isSearchValidationError(err) {
			return w.WriteJSON(400, respBadRequest)
		}
		return w.WriteJSON(500, respInternal)
	}

	out, err := search.AppendQueryResultJSON(w.RespBuf()[:0], s.store, &res)
	if err != nil {
		return w.WriteJSON(500, respInternal)
	}
	return w.WriteJSON(200, out)
}

func isSearchValidationError(err error) bool {
	return errors.Is(err, search.ErrUnknownParam) ||
		errors.Is(err, search.ErrDuplicateParam) ||
		errors.Is(err, search.ErrInvalidParam) ||
		errors.Is(err, search.ErrFuzzyWithoutText) ||
		errors.Is(err, search.ErrAggregateWithCount) ||
		errors.Is(err, search.ErrNoQueryTokens) ||
		errors.Is(err, search.ErrInvalidFuzzy) ||
		errors.Is(err, search.ErrInvalidLimit)
}

func (s *Server) handleFiles(req *Request, w *ResponseWriter, userIDSeg []byte) error {
	switch {
	case bytes.Equal(req.Method, methodPUT):
		return s.handlePutFile(req, w, userIDSeg)
	case bytes.Equal(req.Method, methodGET):
		return s.handleGetFile(req, w, userIDSeg)
	default:
		return w.WriteJSON(405, respMethodNotAllowed)
	}
}

func (s *Server) handlePutFile(req *Request, w *ResponseWriter, userIDSeg []byte) error {
	if req.BodyTooLarge || len(req.Body) > validate.MaxFileBytes {
		return w.WriteJSON(413, respPayloadTooLarge)
	}
	if len(req.RawQuery) != 0 {
		return w.WriteJSON(400, respBadRequest)
	}

	userID, ok := search.ParseStrictQueryUint64(userIDSeg, validate.MinUserID, validate.MaxUserID)
	if !ok {
		return w.WriteJSON(400, respBadRequest)
	}
	if !s.store.Exists(uint32(userID)) {
		return w.WriteJSON(404, respNotFound)
	}
	if !req.HasFileName || req.DupFileName || !validate.ValidateFileName(req.FileName) {
		return w.WriteJSON(400, respBadRequest)
	}
	if len(req.Body) < validate.MinFileBytes {
		return w.WriteJSON(400, respBadRequest)
	}
	if len(req.Body) > validate.MaxFileBytes {
		return w.WriteJSON(413, respPayloadTooLarge)
	}

	if err := s.files.PutFile(uint32(userID), req.FileName, req.Body); err != nil {
		if errors.Is(err, files.ErrFileTooLarge) {
			return w.WriteJSON(413, respPayloadTooLarge)
		}
		if errors.Is(err, files.ErrInvalidUserID) ||
			errors.Is(err, files.ErrInvalidFileName) ||
			errors.Is(err, files.ErrFileTooSmall) {
			return w.WriteJSON(400, respBadRequest)
		}
		return w.WriteJSON(500, respInternal)
	}

	return w.WriteStatusOnly(201)
}

func (s *Server) handleGetFile(req *Request, w *ResponseWriter, userIDSeg []byte) error {
	if len(req.RawQuery) != 0 {
		return w.WriteJSON(400, respBadRequest)
	}

	userID, ok := search.ParseStrictQueryUint64(userIDSeg, validate.MinUserID, validate.MaxUserID)
	if !ok {
		return w.WriteJSON(400, respBadRequest)
	}
	if !s.store.Exists(uint32(userID)) {
		return w.WriteJSON(404, respNotFound)
	}

	buf := files.AcquireIOBuf()
	defer files.ReleaseIOBuf(buf)

	payload, err := s.files.GetFile(uint32(userID), buf)
	if err != nil {
		if errors.Is(err, files.ErrFileNotFound) {
			return w.WriteJSON(404, respNotFound)
		}
		if errors.Is(err, files.ErrInvalidUserID) {
			return w.WriteJSON(400, respBadRequest)
		}
		return w.WriteJSON(500, respInternal)
	}

	return w.WriteOctetStream(200, payload)
}

func (s *Server) handleFlush(req *Request, w *ResponseWriter) error {
	if !bytes.Equal(req.Method, methodPOST) {
		return w.WriteJSON(405, respMethodNotAllowed)
	}
	if req.BodyTooLarge {
		return w.WriteJSON(413, respPayloadTooLarge)
	}
	if len(req.RawQuery) != 0 {
		return w.WriteJSON(400, respBadRequest)
	}
	if err := s.store.Flush(); err != nil {
		return w.WriteJSON(500, respInternal)
	}
	if err := s.files.Flush(); err != nil {
		return w.WriteJSON(500, respInternal)
	}
	return w.WriteJSON(200, bodyFlushed)
}

func decodeQueryComponent(src []byte, dst []byte) ([]byte, bool) {
	needsDecode := false
	for i := 0; i < len(src); i++ {
		if src[i] == '%' || src[i] == '+' {
			needsDecode = true
			break
		}
	}
	if !needsDecode {
		return src, true
	}

	out := dst[:0]
	for i := 0; i < len(src); i++ {
		c := src[i]
		switch c {
		case '+':
			out = append(out, ' ')
		case '%':
			if i+2 >= len(src) {
				return nil, false
			}
			hi, ok1 := hexNibble(src[i+1])
			lo, ok2 := hexNibble(src[i+2])
			if !ok1 || !ok2 {
				return nil, false
			}
			out = append(out, (hi<<4)|lo)
			i += 2
		default:
			out = append(out, c)
		}
	}
	return out, true
}

func hexNibble(c byte) (byte, bool) {
	switch {
	case c >= '0' && c <= '9':
		return c - '0', true
	case c >= 'a' && c <= 'f':
		return c - 'a' + 10, true
	case c >= 'A' && c <= 'F':
		return c - 'A' + 10, true
	default:
		return 0, false
	}
}
