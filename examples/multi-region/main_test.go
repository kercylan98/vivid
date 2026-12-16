package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestMultiRegion_ProfileAcrossEntrypoints(t *testing.T) {
	var addresses [3]string
	var listeners []net.Listener
	for i := range addresses {
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		listeners = append(listeners, listener)
		addresses[i] = listener.Addr().String()
	}
	for _, listener := range listeners {
		require.NoError(t, listener.Close())
	}
	var servers [3]*httptest.Server
	for i := range servers {
		system := newSystem(i+1, addresses, filepath.Join(t.TempDir(), "node.wal"), true)
		require.NoError(t, system.Start())
		t.Cleanup(func() { require.NoError(t, system.Stop(20*time.Second)) })
		servers[i] = httptest.NewServer(handler(system))
		t.Cleanup(servers[i].Close)
	}
	call := func(region int, method, body string) (int, profileResponse) {
		t.Helper()
		request, err := http.NewRequest(method, servers[region].URL+"/profiles/alice", bytes.NewBufferString(body))
		require.NoError(t, err)
		response, err := servers[region].Client().Do(request)
		require.NoError(t, err)
		defer response.Body.Close()
		var value profileResponse
		if response.StatusCode != http.StatusBadRequest && response.StatusCode != http.StatusMethodNotAllowed {
			require.NoError(t, json.NewDecoder(response.Body).Decode(&value))
		} else {
			_, _ = io.Copy(io.Discard, response.Body)
		}
		return response.StatusCode, value
	}
	// 只读等待发现与选主；业务更新始终只发送一次。
	for i := range servers {
		require.Eventually(t, func() bool { status, _ := call(i, http.MethodGet, ""); return status == http.StatusOK }, 20*time.Second, 100*time.Millisecond)
	}
	status, created := call(0, http.MethodPut, `{"display_name":"Alice","expected_version":0,"operation_id":"first"}`)
	require.Equal(t, http.StatusOK, status)
	require.EqualValues(t, 1, created.Profile.Version)
	require.Equal(t, homeRegion("profile", "alice"), created.Region)
	for i := range servers {
		status, value := call(i, http.MethodGet, "")
		require.Equal(t, http.StatusOK, status)
		require.Equal(t, created, value, "各地域入口读取同一身份与状态")
	}
	status, conflict := call(1, http.MethodPut, `{"display_name":"Stale","expected_version":0,"operation_id":"stale"}`)
	require.Equal(t, http.StatusConflict, status)
	require.Equal(t, created.Profile, conflict.Profile)
	status, updated := call(2, http.MethodPut, `{"display_name":"Alice 2","expected_version":1,"operation_id":"second"}`)
	require.Equal(t, http.StatusOK, status)
	require.EqualValues(t, 2, updated.Profile.Version)
	for i := range servers {
		status, value := call(i, http.MethodGet, "")
		require.Equal(t, http.StatusOK, status)
		require.Equal(t, updated, value)
	}
	status, _ = call(0, http.MethodPut, `{"display_name":"invalid"}`)
	require.Equal(t, http.StatusBadRequest, status)
	status, _ = call(0, http.MethodDelete, "")
	require.Equal(t, http.StatusMethodNotAllowed, status)
}
