package main

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"para/internal/catalog"
	"para/internal/operator"
)

func TestPublicDashboardCredentials(t *testing.T) {
	path := testCatalog(t)
	config, err := catalog.Read(path)
	if err != nil {
		t.Fatal(err)
	}
	config.Server.Listen = "0.0.0.0:8180"
	t.Setenv("GROQ_API_KEY", "environment-secret")
	open := func() (*httptest.Server, func()) {
		h, closeStores, err := openHandler(config, "", serverOptions{}, slog.New(slog.DiscardHandler))
		if err != nil {
			t.Fatal(err)
		}
		server := httptest.NewServer(h)
		return server, func() { server.Close(); closeStores() }
	}
	server, closeServer := open()
	page := func() string {
		response, err := http.Get(server.URL + "/admin/")
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		data, _ := io.ReadAll(response.Body)
		if response.StatusCode != 200 || response.Header.Get("WWW-Authenticate") != "" {
			t.Fatal(response.Status)
		}
		for _, secret := range []string{"environment-secret", "saved-secret", "replacement-secret"} {
			if strings.Contains(string(data), secret) {
				t.Fatal("secret disclosed")
			}
		}
		return string(data)
	}
	page()
	adminPost(t, server, "/admin/credentials", "", "https://other.example", "", "provider=groq&action=save&secret=blocked", 403)
	for _, body := range []string{
		"provider=groq&action=save&secret=saved-secret",
		"provider=groq&action=save&secret=replacement-secret",
	} {
		adminPost(t, server, "/admin/credentials", "", server.URL, "", body, 303)
		if !strings.Contains(page(), "재시작 대기") {
			t.Fatal("missing pending state")
		}
	}
	adminPost(t, server, "/admin/credentials", "", server.URL, "", "provider=groq&action=save&secret=bad+key", 400)
	closeServer()
	state, err := operator.Open(config.Server.DBPath + ".operator.db")
	if err != nil {
		t.Fatal(err)
	}
	values, err := state.Credentials(context.Background())
	if err != nil || values["groq"] != "replacement-secret" {
		t.Fatal("replacement not preserved")
	}
	resolved, resolveErr := config.WithCredentials(values).Resolve(nil)
	if resolveErr != nil {
		t.Fatal(resolveErr)
	}
	for _, candidate := range resolved.Candidates(catalog.Auto) {
		if candidate.Provider == "groq" && candidate.APIKey != "replacement-secret" {
			t.Fatal("saved credential not applied to route")
		}
	}
	state.Close()
	info, err := os.Stat(config.Server.DBPath + ".operator.db")
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatal("database permissions")
	}
	server, closeServer = open()
	if strings.Contains(page(), "재시작 대기") {
		t.Fatal("restart did not apply")
	}
	adminPost(t, server, "/admin/credentials", "", server.URL, "", "provider=groq&action=delete", 303)
	closeServer()
	state, _ = operator.Open(config.Server.DBPath + ".operator.db")
	values, _ = state.Credentials(context.Background())
	if v, ok := values["groq"]; !ok || v != "" {
		t.Fatal("delete must suppress environment")
	}
	state.Close()
	server, closeServer = open()
	page()
	adminPost(t, server, "/admin/credentials", "", server.URL, "", "provider=groq&action=reset", 303)
	closeServer()
	state, _ = operator.Open(config.Server.DBPath + ".operator.db")
	defer state.Close()
	values, _ = state.Credentials(context.Background())
	if _, ok := values["groq"]; ok {
		t.Fatal("reset must remove override")
	}
}
