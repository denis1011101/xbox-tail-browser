package main

/*
#include <stdlib.h>
*/
import "C"
import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"sync"
	"time"
	"unsafe"

	"tailscale.com/tsnet"
)

var node struct {
	sync.Mutex
	server *tsnet.Server
	client *http.Client
}

type request struct {
	Method  string
	URL     string
	Headers map[string]string
	Body    []byte
}
type reply struct {
	Status  int
	Headers http.Header
	Body    []byte
	Error   string
}

//export Connect
func Connect(dir, key *C.char) *C.char {
	node.Lock()
	defer node.Unlock()
	if node.client != nil {
		return C.CString("")
	}
	server := &tsnet.Server{Dir: C.GoString(dir), Hostname: "xbox-browser", AuthKey: C.GoString(key)}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if _, err := server.Up(ctx); err != nil {
		server.Close()
		return C.CString(err.Error())
	}
	node.server = server
	node.client = server.HTTPClient()
	node.client.Timeout = 30 * time.Second
	node.client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return C.CString("")
}

func fetch(r request) (reply, error) {
	node.Lock()
	client := node.client
	node.Unlock()
	if client == nil {
		return reply{}, errors.New("Tailscale is disconnected")
	}
	req, err := http.NewRequest(r.Method, r.URL, bytes.NewReader(r.Body))
	if err != nil {
		return reply{}, err
	}
	for k, v := range r.Headers {
		req.Header.Set(k, v)
	}
	res, err := client.Do(req)
	if err != nil {
		return reply{}, err
	}
	defer res.Body.Close()
	const limit = 8 << 20
	body, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
	if err != nil {
		return reply{}, err
	}
	if len(body) > limit {
		return reply{}, errors.New("response exceeds 8 MiB")
	}
	return reply{Status: res.StatusCode, Headers: res.Header, Body: body}, nil
}

//export Fetch
func Fetch(data *C.char) *C.char {
	var r request
	var out reply
	err := json.Unmarshal([]byte(C.GoString(data)), &r)
	if err == nil {
		out, err = fetch(r)
	}
	if err != nil {
		out = reply{Error: err.Error()}
	}
	b, _ := json.Marshal(out)
	return C.CString(string(b))
}

//export Release
func Release(p unsafe.Pointer) { C.free(p) }
func main()                    {}
