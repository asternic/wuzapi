// Package main provides a JSON-RPC 2.0 server over stdin/stdout.
//
// This file implements a stdio-based JSON-RPC 2.0 interface that bridges
// to the existing HTTP API handlers. It enables programmatic access to
// wuzapi functionality through standard input/output, making it suitable
// for use as a subprocess or in headless environments.
//
// The implementation:
//   - Reads newline-delimited JSON-RPC 2.0 requests from stdin
//   - Routes requests to existing HTTP handlers via httptest
//   - Writes JSON-RPC 2.0 responses to stdout
//   - Supports both notification and request/response patterns
//
// JSON-RPC methods map directly to HTTP endpoints (e.g., "user.login"
// maps to POST /user/login). See JSON-RPC-API.md for available methods.
//
// Author: Alvaro Ramirez https://xenodium.com
package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http/httptest"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"

	"github.com/rs/zerolog/log"
)

// ID represents a JSON-RPC 2.0 request/response identifier
// It can be either a string or number per the spec
type ID struct {
	Num      uint64
	Str      string
	IsString bool // true if ID is a string, false if numeric
	IsSet    bool // true if ID was present in JSON (not omitted)
}

// MarshalJSON implements json.Marshaler
func (id ID) MarshalJSON() ([]byte, error) {
	if !id.IsSet {
		return []byte("null"), nil
	}
	if id.IsString {
		return json.Marshal(id.Str)
	}
	return json.Marshal(id.Num)
}

// UnmarshalJSON implements json.Unmarshaler
func (id *ID) UnmarshalJSON(data []byte) error {
	// Try numeric first
	var num uint64
	if err := json.Unmarshal(data, &num); err == nil {
		*id = ID{Num: num, IsString: false, IsSet: true}
		return nil
	}
	// Fall back to string
	var str string
	if err := json.Unmarshal(data, &str); err != nil {
		return err
	}
	*id = ID{Str: str, IsString: true, IsSet: true}
	return nil
}

// String returns the ID as a string for logging/display
func (id ID) String() string {
	if id.IsString {
		return id.Str
	}
	return fmt.Sprintf("%d", id.Num)
}

// jsonRpcRequest represents an incoming JSON request from stdin
type jsonRpcRequest struct {
	ID     ID                     `json:"id"`
	Method string                 `json:"method"`
	Params map[string]interface{} `json:"params,omitempty"`
}

// jsonRpcResponse represents an outgoing JSON response to stdout
// Follows JSON-RPC 2.0 specification
type jsonRpcResponse struct {
	JSONRPC string      `json:"jsonrpc"`
	ID      ID          `json:"id"`
	Result  *jsonResult `json:"result,omitempty"`
	Error   *rpcError   `json:"error,omitempty"`
}

// jsonResult wraps the result value so we can distinguish between
// "no result" (nil pointer, omitted) and "null result" (pointer to nil)
type jsonResult struct {
	Value interface{}
}

// MarshalJSON makes jsonResult marshal as its wrapped value
func (r *jsonResult) MarshalJSON() ([]byte, error) {
	return json.Marshal(r.Value)
}

// rpcError represents a JSON-RPC 2.0 error object
type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// stdioServer handles stdin/stdout JSON-based API by wrapping HTTP handlers
type stdioServer struct {
	server *server
	stdin  io.Reader
	stdout io.Writer
}

// NewStdioServer creates a new stdio server instance
func NewStdioServer(s *server) *stdioServer {
	return &stdioServer{
		server: s,
		stdin:  os.Stdin,
		stdout: os.Stdout,
	}
}

// newStdioServerWithIO creates a stdio server with custom IO streams (for testing)
func newStdioServerWithIO(s *server, stdin io.Reader, stdout io.Writer) *stdioServer {
	return &stdioServer{
		server: s,
		stdin:  stdin,
		stdout: stdout,
	}
}

func (ss *stdioServer) Start() error {
	log.Info().Msg("Starting stdio mode - reading JSON requests from stdin")

	scanner := bufio.NewScanner(ss.stdin)

	const maxCapacity = 512 * 1024 // 512KB
	buf := make([]byte, maxCapacity)
	scanner.Buffer(buf, maxCapacity)

	for scanner.Scan() {
		line := scanner.Bytes()
		if len(line) == 0 {
			continue // Skip empty lines
		}
		ss.handleRequest(line)
	}

	// Scanner stopped, check why
	if err := scanner.Err(); err != nil {
		log.Error().Err(err).Msg("Error reading from stdin")
		return err
	}

	log.Info().Msg("EOF reached on stdin, shutting down")
	return nil
}

func (ss *stdioServer) handleRequest(requestBytes []byte) {
	var req jsonRpcRequest
	if err := json.Unmarshal(requestBytes, &req); err != nil {
		ss.sendError(ID{}, 400, fmt.Sprintf("invalid JSON request: %v", err))
		return
	}
	// ID is required - check if it was present in the JSON
	if !req.ID.IsSet {
		ss.sendError(ID{}, 400, "missing request id")
		return
	}
	if req.Method == "" {
		ss.sendError(req.ID, 400, "missing method")
		return
	}
	log.Info().
		Str("id", req.ID.String()).
		Str("method", req.Method).
		Msg("Processing stdio request")
	ss.routeRequest(&req)
}

func validateSinglePathSegment(val string) bool {
	if val == "" || val == "." || val == ".." {
		return false
	}
	return !strings.ContainsAny(val, "/\\?#\r\n")
}

func formatStdioQueryValue(v interface{}) string {
	if f, ok := v.(float64); ok && f == math.Trunc(f) && !math.IsInf(f, 0) && !math.IsNaN(f) && f >= -9007199254740992 && f <= 9007199254740992 {
		return strconv.FormatInt(int64(f), 10)
	}
	return fmt.Sprint(v)
}

func appendStdioQueryParams(basePath string, params map[string]interface{}, keys ...string) string {
	if len(params) == 0 {
		return basePath
	}
	query := url.Values{}
	for _, key := range keys {
		if value, ok := params[key]; ok && value != nil {
			query.Set(key, formatStdioQueryValue(value))
		}
	}
	if encoded := query.Encode(); encoded != "" {
		return basePath + "?" + encoded
	}
	return basePath
}

// routeRequest dispatches the request to the appropriate HTTP handler
// getUserIdParam extracts, validates, and URL-escapes userId from request params
func (ss *stdioServer) getUserIdParam(req *jsonRpcRequest) (string, bool) {
	userId, ok := req.Params["userId"].(string)
	if !ok || !validateSinglePathSegment(userId) {
		ss.sendError(req.ID, 400, "missing or invalid userId parameter")
		return "", false
	}
	return url.PathEscape(userId), true
}

func (ss *stdioServer) routeRequest(req *jsonRpcRequest) {
	// Map stdio method to HTTP route and method
	var httpMethod, httpPath string

	switch req.Method {
	case "health":
		httpMethod = "GET"
		httpPath = "/health"

	// Admin user management
	case "admin.users.add":
		httpMethod = "POST"
		httpPath = "/admin/users"
	case "admin.users.list":
		httpMethod = "GET"
		httpPath = "/admin/users"
	case "admin.users.get":
		httpMethod = "GET"
		userId, ok := ss.getUserIdParam(req)
		if !ok {
			// Error sent by getUserIdParam.
			return
		}
		httpPath = "/admin/users/" + userId
	case "admin.users.delete":
		httpMethod = "DELETE"
		userId, ok := ss.getUserIdParam(req)
		if !ok {
			// Error sent by getUserIdParam.
			return
		}
		httpPath = "/admin/users/" + userId
	case "admin.users.edit":
		httpMethod = "PUT"
		userId, ok := ss.getUserIdParam(req)
		if !ok {
			// Error sent by getUserIdParam.
			return
		}
		httpPath = "/admin/users/" + userId
	case "admin.users.delete.full":
		httpMethod = "DELETE"
		userId, ok := ss.getUserIdParam(req)
		if !ok {
			// Error sent by getUserIdParam.
			return
		}
		httpPath = "/admin/users/" + userId + "/full"
	case "admin.users.delete.preserve_devices":
		httpMethod = "DELETE"
		userId, ok := ss.getUserIdParam(req)
		if !ok {
			// Error sent by getUserIdParam.
			return
		}
		httpPath = "/admin/users/" + userId + "/preserve-devices"

	// Session management
	case "session.connect":
		httpMethod = "POST"
		httpPath = "/session/connect"
	case "session.qr":
		httpMethod = "GET"
		httpPath = "/session/qr"
	case "session.status":
		httpMethod = "GET"
		httpPath = "/session/status"
	case "session.disconnect":
		httpMethod = "POST"
		httpPath = appendStdioQueryParams("/session/disconnect", req.Params, "clear")
	case "session.logout":
		httpMethod = "POST"
		httpPath = "/session/logout"
	case "session.pairphone":
		httpMethod = "POST"
		httpPath = "/session/pairphone"
	case "session.passkey-response":
		httpMethod = "POST"
		httpPath = "/session/passkey-response"
	case "session.passkey-confirm":
		httpMethod = "POST"
		httpPath = "/session/passkey-confirm"
	case "session.passkey-status":
		httpMethod = "GET"
		httpPath = "/session/passkey-status"
	case "session.history":
		httpMethod = "GET"
		httpPath = appendStdioQueryParams("/session/history", req.Params, "count", "chat_jid", "oldest_msg_id", "oldest_msg_from_me", "oldest_msg_timestamp")
	case "session.history.set":
		httpMethod = "POST"
		httpPath = "/session/history"
	case "session.appstate.reset":
		httpMethod = "POST"
		httpPath = "/session/appstate/reset"
	case "session.proxy":
		httpMethod = "POST"
		httpPath = "/session/proxy"
	case "session.hmac.config":
		httpMethod = "POST"
		httpPath = "/session/hmac/config"
	case "session.hmac.config.get":
		httpMethod = "GET"
		httpPath = "/session/hmac/config"
	case "session.hmac.config.delete":
		httpMethod = "DELETE"
		httpPath = "/session/hmac/config"

	// Messaging
	case "chat.send.raw":
		httpMethod = "POST"
		httpPath = "/chat/send/raw"
	case "chat.send.text":
		httpMethod = "POST"
		httpPath = "/chat/send/text"
	case "chat.send.image":
		httpMethod = "POST"
		httpPath = "/chat/send/image"
	case "chat.send.video":
		httpMethod = "POST"
		httpPath = "/chat/send/video"
	case "chat.send.document":
		httpMethod = "POST"
		httpPath = "/chat/send/document"
	case "chat.send.audio":
		httpMethod = "POST"
		httpPath = "/chat/send/audio"
	case "chat.send.sticker":
		httpMethod = "POST"
		httpPath = "/chat/send/sticker"
	case "chat.send.location":
		httpMethod = "POST"
		httpPath = "/chat/send/location"
	case "chat.send.contact":
		httpMethod = "POST"
		httpPath = "/chat/send/contact"
	case "chat.poll.vote":
		httpMethod = "POST"
		httpPath = "/chat/poll/vote"
	case "chat.send.poll":
		httpMethod = "POST"
		httpPath = "/chat/send/poll"
	case "chat.send.buttons":
		httpMethod = "POST"
		httpPath = "/chat/send/buttons"
	case "chat.send.carousel":
		httpMethod = "POST"
		httpPath = "/chat/send/carousel"
	case "chat.send.list":
		httpMethod = "POST"
		httpPath = "/chat/send/list"
	case "chat.send.edit":
		httpMethod = "POST"
		httpPath = "/chat/send/edit"
	case "chat.delete":
		httpMethod = "POST"
		httpPath = "/chat/delete"
	case "chat.react":
		httpMethod = "POST"
		httpPath = "/chat/react"
	case "chat.archive":
		httpMethod = "POST"
		httpPath = "/chat/archive"
	case "chat.presence":
		httpMethod = "POST"
		httpPath = "/chat/presence"
	case "labels.edit":
		httpMethod = "POST"
		httpPath = "/labels/edit"
	case "labels.chat":
		httpMethod = "POST"
		httpPath = "/labels/chat"
	case "labels.message":
		httpMethod = "POST"
		httpPath = "/labels/message"
	case "chat.mute":
		httpMethod = "POST"
		httpPath = "/chat/mute"
	case "chat.unread":
		httpMethod = "POST"
		httpPath = "/chat/unread"
	case "chat.deletechat":
		httpMethod = "POST"
		httpPath = "/chat/deletechat"
	case "chat.pinchat":
		httpMethod = "POST"
		httpPath = "/chat/pinchat"
	case "chat.star":
		httpMethod = "POST"
		httpPath = "/chat/star"
	case "chat.markplayed":
		httpMethod = "POST"
		httpPath = "/chat/markplayed"
	case "chat.markread":
		httpMethod = "POST"
		httpPath = "/chat/markread"
	case "chat.request-unavailable-message":
		httpMethod = "POST"
		httpPath = "/chat/request-unavailable-message"
	case "chat.download.image":
		httpMethod = "POST"
		httpPath = "/chat/downloadimage"
	case "chat.download.video":
		httpMethod = "POST"
		httpPath = "/chat/downloadvideo"
	case "chat.download.audio":
		httpMethod = "POST"
		httpPath = "/chat/downloadaudio"
	case "chat.download.document":
		httpMethod = "POST"
		httpPath = "/chat/downloaddocument"
	case "chat.conversations", "chat.messages":
		httpMethod = "GET"
		httpPath = appendStdioQueryParams("/chat/"+strings.TrimPrefix(req.Method, "chat."), req.Params, "chat_jid", "limit", "offset", "before")
	case "chat.history":
		httpMethod = "GET"
		chatJID, ok := req.Params["chat_jid"].(string)
		if !ok || chatJID == "" {
			ss.sendError(req.ID, 400, "missing or invalid chat_jid parameter")
			return
		}
		query := url.Values{}
		query.Set("chat_jid", chatJID)
		if limit, ok := req.Params["limit"]; ok && limit != nil {
			query.Set("limit", formatStdioQueryValue(limit))
		}
		httpPath = "/chat/history?" + query.Encode()

	// User info
	case "user.contacts":
		httpMethod = "GET"
		httpPath = "/user/contacts"
	case "user.presence":
		httpMethod = "POST"
		httpPath = "/user/presence"
	case "user.business-profile":
		httpMethod = "POST"
		httpPath = "/user/business-profile"
	case "user.info":
		httpMethod = "POST"
		httpPath = "/user/info"
	case "user.check":
		httpMethod = "POST"
		httpPath = "/user/check"
	case "user.avatar":
		httpMethod = "POST"
		httpPath = "/user/avatar"
	case "user.block":
		httpMethod = "POST"
		httpPath = "/user/block"
	case "user.unblock":
		httpMethod = "POST"
		httpPath = "/user/unblock"
	case "user.lid":
		httpMethod = "GET"
		jid, ok := req.Params["jid"].(string)
		if !ok || !validateSinglePathSegment(jid) {
			ss.sendError(req.ID, 400, "missing or invalid jid parameter")
			return
		}
		httpPath = "/user/lid/" + url.PathEscape(jid)

	case "user.pn":
		httpMethod = "GET"
		lid, ok := req.Params["lid"].(string)
		if !ok || !validateSinglePathSegment(lid) || !validPNLookupLID.MatchString(lid) {
			ss.sendError(req.ID, 400, "missing or invalid lid parameter")
			return
		}
		httpPath = "/user/pn/" + url.PathEscape(lid)

	// Status
	case "status.set.text":
		httpMethod = "POST"
		httpPath = "/status/set/text"

	// Calls
	case "call.reject":
		httpMethod = "POST"
		httpPath = "/call/reject"

	// Group management
	case "group.list":
		httpMethod = "GET"
		httpPath = "/group/list"
	case "group.create":
		httpMethod = "POST"
		httpPath = "/group/create"
	case "group.info":
		httpMethod = "GET"
		httpPath = appendStdioQueryParams("/group/info", req.Params, "groupJID")
	case "group.invitelink":
		httpMethod = "GET"
		httpPath = appendStdioQueryParams("/group/invitelink", req.Params, "groupJID", "reset")
	case "group.photo":
		httpMethod = "POST"
		httpPath = "/group/photo"
	case "group.photo.remove":
		httpMethod = "POST"
		httpPath = "/group/photo/remove"
	case "group.leave":
		httpMethod = "POST"
		httpPath = "/group/leave"
	case "group.name":
		httpMethod = "POST"
		httpPath = "/group/name"
	case "group.topic":
		httpMethod = "POST"
		httpPath = "/group/topic"
	case "group.announce":
		httpMethod = "POST"
		httpPath = "/group/announce"
	case "group.locked":
		httpMethod = "POST"
		httpPath = "/group/locked"
	case "group.memberaddmode":
		httpMethod = "POST"
		httpPath = "/group/memberaddmode"
	case "group.ephemeral":
		httpMethod = "POST"
		httpPath = "/group/ephemeral"
	case "group.join":
		httpMethod = "POST"
		httpPath = "/group/join"
	case "group.inviteinfo":
		httpMethod = "POST"
		httpPath = "/group/inviteinfo"
	case "group.updateparticipants":
		httpMethod = "POST"
		httpPath = "/group/updateparticipants"

	// Newsletter
	case "newsletter.list":
		httpMethod = "GET"
		httpPath = "/newsletter/list"
	case "newsletter.join":
		httpMethod = "POST"
		httpPath = "/newsletter/join"
	case "newsletter.leave":
		httpMethod = "POST"
		httpPath = "/newsletter/leave"
	case "newsletter.mute":
		httpMethod = "POST"
		httpPath = "/newsletter/mute"
	case "newsletter.create":
		httpMethod = "POST"
		httpPath = "/newsletter/create"
	case "newsletter.info":
		httpMethod = "GET"
		httpPath = "/newsletter/info"
		httpPath += stdioQuery(req.Params, "jid", "code")
	case "newsletter.messages":
		httpMethod = "GET"
		httpPath = "/newsletter/messages"
		httpPath += stdioQuery(req.Params, "jid", "count", "before")
	case "newsletter.updates":
		httpMethod = "GET"
		httpPath = "/newsletter/updates"
		httpPath += stdioQuery(req.Params, "jid", "count", "after")
	case "newsletter.subscribe":
		httpMethod = "POST"
		httpPath = "/newsletter/subscribe"
	case "newsletter.react":
		httpMethod = "POST"
		httpPath = "/newsletter/react"
	case "newsletter.markviewed":
		httpMethod = "POST"
		httpPath = "/newsletter/markviewed"
	case "community.list":
		httpMethod = "GET"
		httpPath = "/community/list"
		httpPath += stdioQuery(req.Params, "type")
	case "community.link":
		httpMethod = "POST"
		httpPath = "/community/link"
	case "community.unlink":
		httpMethod = "POST"
		httpPath = "/community/unlink"
	case "community.subgroups":
		httpMethod = "GET"
		httpPath = "/community/subgroups"
		httpPath += stdioQuery(req.Params, "communityJID")
	case "community.participants":
		httpMethod = "GET"
		httpPath = "/community/participants"
		httpPath += stdioQuery(req.Params, "communityJID")
	case "group.members.export":
		httpMethod = "GET"
		httpPath = "/group/members/export"
		httpPath += stdioQuery(req.Params, "groupJID", "format")
	case "group.stats":
		httpMethod = "GET"
		httpPath = "/group/stats"
		httpPath += stdioQuery(req.Params, "groupJID", "days", "tz")

	// Webhook management
	case "webhook.get":
		httpMethod = "GET"
		httpPath = "/webhook"
	case "webhook.set":
		httpMethod = "POST"
		httpPath = "/webhook"
	case "webhook.update":
		httpMethod = "PUT"
		httpPath = "/webhook"
	case "webhook.delete":
		httpMethod = "DELETE"
		httpPath = "/webhook"

	default:
		ss.sendError(req.ID, 404, fmt.Sprintf("unknown method: %s", req.Method))
		return
	}
	ss.executeHTTPHandler(req, httpMethod, httpPath)
}

// executeHTTPHandler wraps the existing HTTP handler and adapts it for stdio
func (ss *stdioServer) executeHTTPHandler(req *jsonRpcRequest, httpMethod, httpPath string) {
	// Create a mock HTTP request
	var body io.Reader
	if req.Params != nil && len(req.Params) > 0 {
		// Strict endpoints accept authentication only in headers. Keep legacy
		// payloads intact: admin user creation uses token as a data field.
		strictPayload := false
		switch httpPath {
		case "/chat/mute", "/chat/unread", "/chat/deletechat", "/labels/edit", "/labels/chat", "/labels/message", "/chat/poll/vote", "/user/business-profile", "/session/appstate/reset":
			strictPayload = true
		}
		payload := make(map[string]interface{}, len(req.Params))
		for key, value := range req.Params {
			if strictPayload && (key == "token" || key == "adminToken") {
				continue
			}
			payload[key] = value
		}
		jsonParams, err := json.Marshal(payload)
		if err != nil {
			ss.sendError(req.ID, 400, fmt.Sprintf("invalid params: %v", err))
			return
		}
		body = bytes.NewReader(jsonParams)
	}

	if _, err := url.ParseRequestURI(httpPath); err != nil {
		ss.sendError(req.ID, 400, fmt.Sprintf("invalid request path: %v", err))
		return
	}

	httpReq := httptest.NewRequest(httpMethod, httpPath, body)
	httpReq.Header.Set("Content-Type", "application/json")

	// Set user token header (for user authentication)
	if token, ok := req.Params["token"].(string); ok {
		httpReq.Header.Set("token", token)
	}
	// Set admin token header (for admin authentication)
	if adminToken, ok := req.Params["adminToken"].(string); ok {
		httpReq.Header.Set("Authorization", adminToken)
	}

	recorder := httptest.NewRecorder()
	ss.server.router.ServeHTTP(recorder, httpReq)
	ss.convertHTTPResponse(req.ID, recorder)
}

// convertHTTPResponse converts an HTTP response to a stdio response
func (ss *stdioServer) convertHTTPResponse(requestID ID, recorder *httptest.ResponseRecorder) {
	statusCode := recorder.Code
	responseBody := recorder.Body.Bytes()

	var responseData interface{}
	if len(responseBody) > 0 {
		if err := json.Unmarshal(responseBody, &responseData); err != nil {
			// If it's not JSON, just use the raw string
			responseData = string(responseBody)
		}
	}

	success := statusCode >= 200 && statusCode < 300

	if respMap, ok := responseData.(map[string]interface{}); ok {
		// If it's already in wuzapi format, extract the data/error
		if data, hasData := respMap["data"]; hasData {
			ss.sendSuccess(requestID, statusCode, data)
			return
		}
		if errMsg, hasError := respMap["error"]; hasError {
			if errStr, ok := errMsg.(string); ok {
				ss.sendError(requestID, statusCode, errStr)
				return
			}
		}
		ss.sendSuccess(requestID, statusCode, respMap)
		return
	}

	// For non-JSON or simple responses
	if success {
		ss.sendSuccess(requestID, statusCode, responseData)
	} else {
		errorMsg := "request failed"
		if str, ok := responseData.(string); ok && str != "" {
			errorMsg = str
		}
		ss.sendError(requestID, statusCode, errorMsg)
	}
}

func (ss *stdioServer) sendSuccess(id ID, code int, data interface{}) {
	response := jsonRpcResponse{
		JSONRPC: "2.0",
		ID:      id,
		Result:  &jsonResult{Value: data},
	}
	ss.writeResponse(response)
}

func (ss *stdioServer) sendError(id ID, code int, errorMsg string) {
	response := jsonRpcResponse{
		JSONRPC: "2.0",
		ID:      id,
		Error: &rpcError{
			Code:    code,
			Message: errorMsg,
		},
	}
	ss.writeResponse(response)
}

var stdioOutputMu sync.Mutex

func (ss *stdioServer) writeResponse(response jsonRpcResponse) {
	// Marshalled response as single line
	responseBytes, err := json.Marshal(response)
	if err != nil {
		log.Error().Err(err).Msg("Failed to marshal response")
		fallback := jsonRpcResponse{
			JSONRPC: "2.0",
			ID:      response.ID,
			Error: &rpcError{
				Code:    -32603,
				Message: "Internal error: failed to marshal response",
			},
		}
		responseBytes, err = json.Marshal(fallback)
		if err != nil {
			log.Error().Err(err).Msg("Failed to marshal fallback response")
			return
		}
	}

	// Write to stdout with newline
	stdioOutputMu.Lock()
	fmt.Fprintf(ss.stdout, "%s\n", string(responseBytes))
	stdioOutputMu.Unlock()

	// Log with appropriate fields based on response type
	logEvent := log.Debug().Str("id", response.ID.String())
	if response.Error != nil {
		logEvent.Bool("success", false).Int("code", response.Error.Code).Str("error", response.Error.Message)
	} else {
		logEvent.Bool("success", true)
	}
	logEvent.Msg("Sent stdio response")
}

// jsonRpcNotification represents a one-way notification (no id, no response expected)
// Follows JSON-RPC 2.0 specification
type jsonRpcNotification struct {
	JSONRPC string                 `json:"jsonrpc"`
	Method  string                 `json:"method"`
	Params  map[string]interface{} `json:"params,omitempty"`
}

// SendNotification sends a JSON-RPC notification to stdout (webhooks in stdio mode)
// Notifications and responses share a lock for complete JSON lines.
func (s *server) SendNotification(method string, params map[string]interface{}) {
	if s.mode != Stdio {
		return
	}

	notification := map[string]interface{}{"jsonrpc": "2.0", "method": method}
	if len(params) > 0 {
		notification["params"] = params
	}
	body, err := prepareMediaJSON(notification)
	if err != nil {
		log.Error().Err(err).Msg("Failed to prepare notification")
		return
	}
	defer body.Close()
	if err = writeMediaNotification(os.Stdout, body); err != nil {
		log.Error().Err(err).Msg("Failed to write notification")
	}
}

func writeMediaNotification(w io.Writer, body *mediaFile) error {
	reader, err := body.Open()
	if err != nil {
		return err
	}
	defer reader.Close()
	stdioOutputMu.Lock()
	defer stdioOutputMu.Unlock()
	if _, err = io.Copy(w, reader); err != nil {
		return err
	}
	_, err = io.WriteString(w, "\n")
	return err
}

// stdioQuery turns selected params into a query string for GET routes.
func stdioQuery(params map[string]interface{}, keys ...string) string {
	query := url.Values{}
	for _, key := range keys {
		if value, ok := params[key]; ok && value != nil {
			if f, isFloat := value.(float64); isFloat && f == float64(int64(f)) {
				query.Set(key, strconv.FormatInt(int64(f), 10))
			} else {
				query.Set(key, fmt.Sprint(value))
			}
		}
	}
	if len(query) == 0 {
		return ""
	}
	return "?" + query.Encode()
}
