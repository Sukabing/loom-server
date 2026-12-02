package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestAdminTerminalOnlyByDefault(t *testing.T) {
	s, _, _, _ := newUploadTestHandler(t, 1<<20)
	s.adminToken = "test-admin-token"

	for _, web := range []bool{false, true} {
		s.adminWebUI = web
		router := s.routes()
		webStatus, cookieStatus := http.StatusNotFound, http.StatusUnauthorized
		if web {
			webStatus, cookieStatus = http.StatusOK, http.StatusOK
		}
		cases := []struct {
			method, path, body string
			header, cookie     bool
			want               int
		}{
			{"GET", "/health", "", false, false, http.StatusOK},
			{"GET", "/admin/api/overview", "", true, false, http.StatusOK},
			{"GET", "/admin/api/overview", "", false, false, http.StatusUnauthorized},
			{"GET", "/admin", "", false, false, webStatus},
			{"POST", "/admin/api/login", `{"token":"test-admin-token"}`, false, false, webStatus},
			{"GET", "/admin/api/overview", "", false, true, cookieStatus},
		}
		for _, tc := range cases {
			req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
			if tc.header {
				req.Header.Set(adminTokenHeader, s.adminToken)
			}
			if tc.cookie {
				req.AddCookie(&http.Cookie{Name: "loom_admin", Value: s.adminToken})
			}
			res := httptest.NewRecorder()
			router.ServeHTTP(res, req)
			if res.Code != tc.want {
				t.Errorf("web UI %t: %s %s = %d, want %d", web, tc.method, tc.path, res.Code, tc.want)
			}
		}
	}
}
