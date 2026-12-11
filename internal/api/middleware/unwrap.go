package middleware

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"

	"github.com/gin-gonic/gin"
)

// bufferedResponseWriter captures the response body for post-processing
type bufferedResponseWriter struct {
	gin.ResponseWriter
	body       *bytes.Buffer
	statusCode int
}

func (w *bufferedResponseWriter) Write(data []byte) (int, error) {
	return w.body.Write(data)
}

func (w *bufferedResponseWriter) WriteHeader(code int) {
	w.statusCode = code
}

// ResponseUnwrapper middleware unwraps the standard {success, data, error, code, time}
// response envelope so that:
//   - Success responses return only the "data" field as the JSON body
//   - Error responses return {error, code} without the envelope
//
// This is needed because the frontend expects raw data, not the wrapper.
func ResponseUnwrapper() gin.HandlerFunc {
	return func(c *gin.Context) {
		// Skip WebSocket upgrade requests
		if c.GetHeader("Upgrade") == "websocket" {
			c.Next()
			return
		}

		// Create buffered writer
		bw := &bufferedResponseWriter{
			ResponseWriter: c.Writer,
			body:           &bytes.Buffer{},
			statusCode:     http.StatusOK,
		}
		c.Writer = bw

		// Process request
		c.Next()

		// Get the buffered body
		originalBody := bw.body.Bytes()
		if len(originalBody) == 0 {
			// No body written — write status and return
			bw.ResponseWriter.WriteHeader(bw.statusCode)
			return
		}

		// Try to parse as envelope
		var envelope struct {
			Success bool            `json:"success"`
			Data    json.RawMessage `json:"data,omitempty"`
			Error   string          `json:"error,omitempty"`
			Code    string          `json:"code,omitempty"`
		}

		if err := json.Unmarshal(originalBody, &envelope); err != nil {
			// Not a valid JSON envelope — write original body as-is
			bw.ResponseWriter.WriteHeader(bw.statusCode)
			bw.ResponseWriter.Write(originalBody)
			return
		}

		// Check if this looks like our envelope (has "success" field)
		// We detect this by checking if the parsed envelope has meaningful content
		var rawMap map[string]json.RawMessage
		if err := json.Unmarshal(originalBody, &rawMap); err != nil {
			bw.ResponseWriter.WriteHeader(bw.statusCode)
			bw.ResponseWriter.Write(originalBody)
			return
		}

		// If no "success" field in the JSON, it's not our envelope — pass through
		if _, hasSuccess := rawMap["success"]; !hasSuccess {
			bw.ResponseWriter.WriteHeader(bw.statusCode)
			bw.ResponseWriter.Write(originalBody)
			return
		}

		var outputBody []byte

		if envelope.Success {
			// Success response — return only the data field
			if len(envelope.Data) > 0 && string(envelope.Data) != "null" {
				outputBody = []byte(envelope.Data)
			} else {
				// No data — return empty object
				outputBody = []byte("{}")
			}
		} else {
			// Error response — return {error, code}
			errResp := gin.H{
				"error": envelope.Error,
			}
			if envelope.Code != "" {
				errResp["code"] = envelope.Code
			}
			var marshalErr error
			outputBody, marshalErr = json.Marshal(errResp)
			if marshalErr != nil {
				// Fallback to simple error response
				outputBody = []byte(`{"error":"internal error"}`)
			}
		}

		// Write the unwrapped response with proper Content-Length
		bw.ResponseWriter.Header().Set("Content-Type", "application/json; charset=utf-8")
		bw.ResponseWriter.Header().Set("Content-Length", fmt.Sprintf("%d", len(outputBody)))
		bw.ResponseWriter.WriteHeader(bw.statusCode)
		bw.ResponseWriter.Write(outputBody)
	}
}
