// Copyright 2021 The Casdoor Authors. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package casdoorsdk

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"strings"
	"time"
)

func (c *Client) GetUrl(action string, queryMap map[string]string) string {
	query := ""
	for k, v := range queryMap {
		query += fmt.Sprintf("%s=%s&", url.QueryEscape(k), url.QueryEscape(v))
	}
	query = strings.TrimRight(query, "&")

	return fmt.Sprintf("%s/api/%s?%s", c.Endpoint, action, query)
}

// GetId returns the Casdoor object ID ("owner/name") of an object owned by an
// organization. If name is already a qualified "owner/name" ID, it is returned
// as-is, so that a client can also address objects that live outside of its own
// organization. Object names never contain a slash in Casdoor.
func (c *Client) GetId(name string) string {
	return getId(name, c.OrganizationName)
}

// getAdminId is GetId for the object types that are owned by "admin" instead of
// by an organization: organization, application, token and LDAP server.
func getAdminId(name string) string {
	return getId(name, "admin")
}

func getId(name string, defaultOwner string) string {
	if strings.Contains(name, "/") {
		return name
	}

	return defaultOwner + "/" + name
}

// getOwner returns the owner of an object about to be sent to the server: the
// one set by the caller, falling back to defaultOwner when the caller left it
// empty. Callers must apply it before building the request ID, so that the ID
// in the query string and the owner in the request body always agree.
func getOwner(owner string, defaultOwner string) string {
	if owner == "" {
		return defaultOwner
	}

	return owner
}

func createFormFile(formData map[string][]byte) (string, io.Reader, error) {
	// https://tonybai.com/2021/01/16/upload-and-download-file-using-multipart-form-over-http/

	body := new(bytes.Buffer)
	w := multipart.NewWriter(body)

	for k, v := range formData {
		pw, err := w.CreateFormFile(k, "file")
		if err != nil {
			panic(err)
		}

		_, err = pw.Write(v)
		if err != nil {
			panic(err)
		}
	}

	if err := w.Close(); err != nil {
		return "", nil, err
	}

	return w.FormDataContentType(), body, nil
}

func createForm(formData map[string]string) (string, io.Reader, error) {
	body := new(bytes.Buffer)
	w := multipart.NewWriter(body)
	for k, v := range formData {
		if err := w.WriteField(k, v); err != nil {
			return "", nil, err
		}
	}
	if err := w.Close(); err != nil {
		return "", nil, err
	}

	return w.FormDataContentType(), body, nil
}

func GetCurrentTime() string {
	timestamp := time.Now().Unix()
	tm := time.Unix(timestamp, 0)
	return tm.Format(time.RFC3339)
}

// setAuthHeader sets the "Authorization" header of the request. The user's access token is
// used when the client has one, so that the API is called as the user instead of as the
// application. Otherwise the application's client ID and client secret are used.
//
// On a client created with WithUserToken(), the (possibly renewed) access token is fetched
// from the token manager, which may transparently renew an expired one. The returned token is
// the one actually put on the request, so the caller can renew it after an expiration error
// only when it has not been replaced by another goroutine in the meantime.
func (c *Client) setAuthHeader(req *http.Request) (string, error) {
	if c.tokens != nil {
		accessToken, err := c.tokens.getToken(c.getContext())
		if err != nil {
			return "", err
		}
		req.Header.Set("Authorization", "Bearer "+accessToken)
		return accessToken, nil
	}

	if c.AccessToken != "" {
		req.Header.Set("Authorization", "Bearer "+c.AccessToken)
		return c.AccessToken, nil
	}

	req.SetBasicAuth(c.ClientId, c.ClientSecret)
	return "", nil
}

// isExpiredTokenResponse reports whether the server rejected the request because the bearer
// token is missing, expired or otherwise no longer valid: such a response is the signal to
// renew the access token and retry once.
func isExpiredTokenResponse(statusCode int, body []byte) bool {
	if statusCode == http.StatusUnauthorized {
		return true
	}

	if statusCode != http.StatusForbidden {
		return false
	}

	var response Response
	if err := json.Unmarshal(body, &response); err != nil {
		return false
	}

	msg := strings.ToLower(response.Msg)
	return strings.Contains(msg, "token") &&
		(strings.Contains(msg, "expire") || strings.Contains(msg, "expired") ||
			strings.Contains(msg, "invalid") || strings.Contains(msg, "unauthorized"))
}

// doRequestWithUserToken sends an authenticated API request on a WithUserToken() client and,
// if the server rejects it because the access token expired, renews the token once and retries
// the very same request with the new token. Renewal is coordinated by the token manager, so
// concurrent requests share a single renewal and its result.
//
// buildRequest must create a fresh *http.Request (including a replayable body) each time it is
// called. Clients without a token manager call buildRequest once and never retry.
func (c *Client) doRequestWithUserToken(buildRequest func() (*http.Request, error)) ([]byte, error) {
	if c.tokens == nil {
		req, err := buildRequest()
		if err != nil {
			return nil, err
		}
		if _, err := c.setAuthHeader(req); err != nil {
			return nil, err
		}
		respBytes, statusCode, err := c.sendRequestRaw(req)
		if err != nil {
			return nil, err
		}
		return c.checkResponseStatus(statusCode, respBytes)
	}

	req, err := buildRequest()
	if err != nil {
		return nil, err
	}
	accessToken, err := c.setAuthHeader(req)
	if err != nil {
		return nil, err
	}

	respBytes, statusCode, err := c.sendRequestRaw(req)
	if err != nil {
		return nil, err
	}

	if !isExpiredTokenResponse(statusCode, respBytes) {
		return c.checkResponseStatus(statusCode, respBytes)
	}

	// the access token died between the expiry check and the call: renew it (single-flight
	// with the other goroutines) and replay the request once with the fresh token.
	if _, err := c.tokens.refreshAfterRejectedRequest(c.getContext(), accessToken); err != nil {
		return nil, err
	}

	retryReq, err := buildRequest()
	if err != nil {
		return nil, err
	}
	if _, err := c.setAuthHeader(retryReq); err != nil {
		return nil, err
	}

	retryBytes, retryStatus, err := c.sendRequestRaw(retryReq)
	if err != nil {
		return nil, err
	}
	return c.checkResponseStatus(retryStatus, retryBytes)
}

// sendRequestRaw performs the HTTP call and returns the body together with the status code, so
// that the caller can inspect an expired-token response before the status-code policy applies.
func (c *Client) sendRequestRaw(req *http.Request) ([]byte, int, error) {
	for key, value := range c.CustomHeaders {
		req.Header.Set(key, value)
	}

	resp, err := client.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer func(Body io.ReadCloser) {
		_ = Body.Close()
	}(resp.Body)

	respBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, resp.StatusCode, err
	}

	return respBytes, resp.StatusCode, nil
}

// checkResponseStatus applies the SDK's historical status-code policy: only 200 and 403 are
// accepted as a response whose body the caller can parse.
func (c *Client) checkResponseStatus(statusCode int, respBytes []byte) ([]byte, error) {
	if statusCode != http.StatusOK && statusCode != http.StatusForbidden {
		return nil, fmt.Errorf("status code: %d, status: %s, body: %s",
			statusCode, http.StatusText(statusCode), string(respBytes))
	}

	return respBytes, nil
}

// DoGetResponse is a general function to get response from param url through HTTP Get method.
func (c *Client) DoGetResponse(url string) (*Response, error) {
	respBytes, err := c.doGetBytesRawWithoutCheck(url)
	if err != nil {
		return nil, err
	}

	var response Response
	err = json.Unmarshal(respBytes, &response)
	if err != nil {
		return nil, err
	}

	if response.Status != "ok" {
		return nil, fmt.Errorf(response.Msg)
	}

	return &response, nil
}

// DoGetBytes is a general function to get response data in bytes from param url through HTTP Get method.
func (c *Client) DoGetBytes(url string) ([]byte, error) {
	response, err := c.DoGetResponse(url)
	if err != nil {
		return nil, err
	}

	res, err := json.Marshal(response.Data)
	if err != nil {
		return nil, err
	}

	return res, nil
}

// DoGetBytesRaw is a general function to get response from param url through HTTP Get method.
func (c *Client) DoGetBytesRaw(url string) ([]byte, error) {
	respBytes, err := c.doGetBytesRawWithoutCheck(url)
	if err != nil {
		return nil, err
	}

	var response Response
	err = json.Unmarshal(respBytes, &response)
	if err == nil && response.Status == "error" {
		return nil, errors.New(response.Msg)
	}

	return respBytes, nil
}

func (c *Client) DoPost(action string, queryMap map[string]string, postBytes []byte, isForm, isFile bool) (*Response, error) {
	url := c.GetUrl(action, queryMap)

	var err error
	var contentType string
	var body io.Reader
	if isForm {
		if isFile {
			contentType, body, err = createFormFile(map[string][]byte{"file": postBytes})
			if err != nil {
				return nil, err
			}
		} else {
			var params map[string]string
			err = json.Unmarshal(postBytes, &params)
			if err != nil {
				return nil, err
			}

			contentType, body, err = createForm(params)
			if err != nil {
				return nil, err
			}
		}
	} else {
		contentType = "text/plain;charset=UTF-8"
		body = bytes.NewReader(postBytes)
	}

	respBytes, err := c.DoPostBytesRaw(url, contentType, body)
	if err != nil {
		return nil, err
	}

	var response Response
	err = json.Unmarshal(respBytes, &response)
	if err != nil {
		return nil, err
	}

	if response.Status != "ok" {
		return nil, fmt.Errorf(response.Msg)
	}

	return &response, nil
}

// DoPostBytesRaw is a general function to post a request from url, body through HTTP Post method.
func (c *Client) DoPostBytesRaw(url string, contentType string, body io.Reader) ([]byte, error) {
	if contentType == "" {
		contentType = "text/plain;charset=UTF-8"
	}

	// Buffer the body once so that the request can be replayed after a token renewal. The
	// standard library would do the same buffering when ContentLength is unknown; doing it
	// here also covers bytes.Reader-like bodies that are consumed by the first attempt.
	var bodyBytes []byte
	if body != nil {
		var err error
		bodyBytes, err = io.ReadAll(body)
		if err != nil {
			return nil, err
		}
	}

	return c.doRequestWithUserToken(func() (*http.Request, error) {
		var reqBody io.Reader
		if bodyBytes != nil {
			reqBody = bytes.NewReader(bodyBytes)
		}
		req, err := http.NewRequestWithContext(c.getContext(), "POST", url, reqBody)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", contentType)
		return req, nil
	})
}

// doGetBytesRawWithoutCheck is a general function to get response from param url through HTTP Get method without checking response status
func (c *Client) doGetBytesRawWithoutCheck(url string) ([]byte, error) {
	return c.doRequestWithUserToken(func() (*http.Request, error) {
		return http.NewRequestWithContext(c.getContext(), "GET", url, nil)
	})
}
