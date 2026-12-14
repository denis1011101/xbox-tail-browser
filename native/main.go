package main

/*
#include <stdlib.h>
*/
import "C"
import (
	"context"
	"encoding/json"
	"time"
	"unsafe"

	"tailscale.com/tsnet"
)

var node = &tunnelManager{}

//export ConnectV3
func ConnectV3(dir, key, exitIP *C.char, generation *C.longlong) *C.char {
	gen, err := node.switchTunnel(func(replacing bool) (*tunnel, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		if node.server == nil {
			s := &tsnet.Server{Dir: C.GoString(dir), Hostname: "xbox-browser", AuthKey: C.GoString(key)}
			if _, err := s.Up(ctx); err != nil {
				s.Close()
				return nil, err
			}
			s.AuthKey = ""
			// Keep the registered node alive if only the exit IP needs correcting.
			node.server = s
		} else if !replacing {
			refreshNetwork(node.server)
		}
		return configure(ctx, node.server, C.GoString(exitIP))
	})
	*generation = C.longlong(gen)
	if err != nil {
		return C.CString(err.Error())
	}
	return C.CString("")
}

//export RepairTunnel
func RepairTunnel() *C.char {
	if err := node.repair(time.Now()); err != nil {
		return C.CString(err.Error())
	}
	return C.CString("")
}

// Return metadata separately. Video chunks must never pass through base64
// or a UTF-16 string. The caller owns both allocations and calls Release.
//
//export FetchV2
func FetchV2(data *C.char, body *unsafe.Pointer, length *C.int) *C.char {
	*body, *length = nil, 0
	var r request
	var out reply
	err := json.Unmarshal([]byte(C.GoString(data)), &r)
	if err == nil {
		out, err = node.fetch(r)
	}
	if err != nil {
		out = reply{Error: err.Error()}
	} else if len(out.Body) > 0 {
		*body, *length = C.CBytes(out.Body), C.int(len(out.Body))
	}
	b, _ := json.Marshal(out)
	return C.CString(string(b))
}

//export Release
func Release(p unsafe.Pointer) { C.free(p) }
func main()                    {}
