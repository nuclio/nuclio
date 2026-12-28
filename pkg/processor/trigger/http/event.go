/*
Copyright 2023 The Nuclio Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package http

import (
	"time"

	"github.com/nuclio/nuclio/pkg/common/headers"

	"github.com/nuclio/nuclio-sdk-go"
	"github.com/valyala/fasthttp"
)

// allows accessing fasthttp.RequestCtx as a event.Sync
type Event struct {
	nuclio.AbstractEvent
	ctx *fasthttp.RequestCtx

	// externalAuth is set when the function authenticates callers in external mode
	externalAuth bool
}

// GetContentType returns the content type of the body
func (e *Event) GetContentType() string {
	return e.GetHeaderString("Content-Type")
}

// GetBody returns the body of the event
func (e *Event) GetBody() []byte {
	return e.ctx.Request.Body()
}

// GetHeaderByteSlice returns the header by name as a byte slice
func (e *Event) GetHeaderByteSlice(key string) []byte {

	// TODO: consider lifetime of the header. User may not keep a reference
	return e.ctx.Request.Header.Peek(key)
}

// GetHeader returns the header by name as an interface{}
func (e *Event) GetHeader(key string) interface{} {
	return e.GetHeaderByteSlice(key)
}

// GetHeaders loads all headers into a map of string / interface{}
func (e *Event) GetHeaders() map[string]interface{} {
	headers := make(map[string]interface{})
	for key, value := range e.ctx.Request.Header.All() {
		headers[string(key)] = string(value)
	}
	return headers
}

// GetHeaderString returns the header by name as a string
func (e *Event) GetHeaderString(key string) string {
	return string(e.GetHeaderByteSlice(key))
}

// GetPath returns the method of the event, if applicable
func (e *Event) GetMethod() string {
	return string(e.ctx.Request.Header.Method())
}

// GetPath returns the path of the event
func (e *Event) GetPath() string {
	return string(e.ctx.Request.URI().Path())
}

// GetFieldByteSlice returns the field by name as a byte slice
func (e *Event) GetFieldByteSlice(key string) []byte {
	return e.ctx.QueryArgs().Peek(key)
}

// GetFieldString returns the field by name as a string
func (e *Event) GetFieldString(key string) string {
	return string(e.GetFieldByteSlice(key))
}

// GetFieldInt returns the field by name as an integer
func (e *Event) GetFieldInt(key string) (int, error) {
	return e.ctx.QueryArgs().GetUint(key)
}

// GetFields loads all query parameters into a map of string / interface{}.
// Repeated query parameters (e.g. ?tags=new&tags=featured) are exposed as
// []string; single-value parameters are exposed as string for backward compatibility.
func (e *Event) GetFields() map[string]interface{} {
	valuesByKey := make(map[string][]string)
	for key, value := range e.ctx.QueryArgs().All() {
		keyStr := string(key)
		valuesByKey[keyStr] = append(valuesByKey[keyStr], string(value))
	}
	fields := make(map[string]interface{}, len(valuesByKey))
	for key, values := range valuesByKey {
		if len(values) == 1 {
			fields[key] = values[0]
		} else {
			fields[key] = values
		}
	}
	return fields
}

// GetTimestamp returns when the event originated
func (e *Event) GetTimestamp() time.Time {
	return e.ctx.Time()
}

// GetAuthInfo returns the caller's verified identity, or nil when the function does not use external authentication
func (e *Event) GetAuthInfo() *nuclio.AuthInfo {
	if !e.externalAuth {
		return nil
	}

	return &nuclio.AuthInfo{
		Issuer:   e.GetHeaderString(headers.NuclioAuthIssuer),
		Identity: e.GetHeaderString(headers.NuclioAuthIdentity),
	}
}
