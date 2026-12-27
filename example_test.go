package requests_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"time"

	"github.com/agentable/go-requests"
)

func ExampleClient_Get() {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"id":1,"title":"delectus aut autem"}`)
	}))
	defer server.Close()

	type post struct {
		ID    int    `json:"id"`
		Title string `json:"title"`
	}

	client, err := requests.New(
		requests.WithBaseURL(server.URL),
		requests.WithTimeout(5*time.Second),
		requests.WithoutProxy(),
	)
	if err != nil {
		fmt.Println("client error:", err)
		return
	}
	defer client.CloseIdleConnections()

	resp, err := client.Get("/posts/{id}").PathParam("id", "1").Send(context.Background())
	if err != nil {
		fmt.Println("request error:", err)
		return
	}

	var p post
	if err := resp.DecodeJSON(&p); err != nil {
		fmt.Println("decode error:", err)
		return
	}

	fmt.Println(p.ID, p.Title)
	// Output:
	// 1 delectus aut autem
}

func ExampleParseRetryAfter() {
	now := time.Date(2026, time.July, 31, 12, 0, 0, 0, time.UTC)
	fmt.Println(requests.ParseRetryAfter("120", now))
	fmt.Println(requests.ParseRetryAfter("Fri, 31 Jul 2026 12:02:00 GMT", now))
	fmt.Println(requests.ParseRetryAfter("0", now))
	fmt.Println(requests.ParseRetryAfter("9223372037", now))
	// Output:
	// 2m0s true
	// 2m0s true
	// 0s true
	// 0s false
}

func ExampleWithSharedHTTPClient() {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	owner := server.Client()
	defer owner.CloseIdleConnections()

	client, err := requests.New(requests.WithSharedHTTPClient(owner), requests.WithoutRetry())
	if err != nil {
		fmt.Println(err)
		return
	}
	response, err := client.Get(server.URL).Send(context.Background())
	if err != nil {
		fmt.Println(err)
		return
	}
	fmt.Println(response.StatusCode())
	// Output: 204
}
