// belay-hold keeps terminal sessions running for belay, on this machine or on a host belay reaches over ssh.
// It needs nothing installed: one static binary, kept in ~/.belay/bin.
//
//	belay-hold connect   relay stdin/stdout to the holder, starting it if need be (what belay runs over ssh)
//	belay-hold daemon    run the holder in the foreground
//	belay-hold ensure    start the holder if it is not running, and print its socket
//	belay-hold hook <agent>   report an agent's hook (its JSON on stdin) for the session it runs in
//	belay-hold version
package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"
)

// version is set when the binary is built (-ldflags "-X main.version=...").
var version = "dev"

func main() {
	noInherit()
	dir := os.Getenv("BELAY_HOLD_DIR")
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			fatal("no home directory: %v", err)
		}
		dir = filepath.Join(home, ".belay")
	}
	cmd := "connect"
	if len(os.Args) > 1 {
		cmd = os.Args[1]
	}
	switch cmd {
	case "version", "--version":
		fmt.Printf("%s %d\n", version, ProtoVersion)
	case "daemon":
		if f, err := os.OpenFile(filepath.Join(dir, "hold.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600); err == nil && os.Getenv("BELAY_HOLD_LOG_STDERR") == "" {
			log.SetOutput(f)
		}
		if err := runDaemon(dir); err != nil {
			fatal("%v", err)
		}
	case "ensure":
		if err := installScripts(dir); err != nil {
			fatal("could not write the setup scripts: %v", err)
		}
		if _, err := ensure(dir); err != nil {
			fatal("%v", err)
		}
		fmt.Println(sockPath(dir))
	case "connect":
		if err := installScripts(dir); err != nil {
			fatal("could not write the setup scripts: %v", err)
		}
		conn, err := ensure(dir)
		if err != nil {
			fatal("%v", err)
		}
		relay(conn)
	case "hook":
		agent := ""
		if len(os.Args) > 2 {
			agent = os.Args[2]
		}
		if err := sendHook(dir, agent); err != nil {
			fatal("%v", err)
		}
	default:
		fatal("usage: belay-hold connect|daemon|ensure|hook|version")
	}
}

func fatal(f string, a ...any) {
	fmt.Fprintf(os.Stderr, "belay-hold: "+f+"\n", a...)
	os.Exit(1)
}

// ensure connects to the holder, starting it first if it is not running: this binary again, as `daemon`, in
// a session of its own, so it outlives the ssh connection or the app that started it.
func ensure(dir string) (net.Conn, error) {
	sock := sockPath(dir)
	if c, err := net.Dial("unix", sock); err == nil {
		return c, nil
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	self, err := os.Executable()
	if err != nil {
		return nil, err
	}
	null, err := os.OpenFile(os.DevNull, os.O_RDWR, 0)
	if err != nil {
		return nil, err
	}
	cmd := exec.Command(self, "daemon")
	cmd.Stdin, cmd.Stdout, cmd.Stderr = null, null, null
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	go cmd.Wait() // a second holder exits at once; this reaps it
	for i := 0; i < 100; i++ {
		if c, err := net.Dial("unix", sock); err == nil {
			return c, nil
		}
		time.Sleep(50 * time.Millisecond)
	}
	return nil, fmt.Errorf("the holder did not start; see %s", filepath.Join(dir, "hold.log"))
}

// relay joins stdin/stdout to the holder until either side ends.
func relay(conn net.Conn) {
	done := make(chan struct{}, 2)
	go func() { io.Copy(conn, os.Stdin); done <- struct{}{} }()
	go func() { io.Copy(os.Stdout, conn); done <- struct{}{} }()
	<-done
	conn.Close()
}

// sendHook hands an agent's hook payload (JSON on stdin) to the holder, for the session this runs in: the
// holder passes it to belay over the connection belay already has, whatever that is. Only the payload's plain
// values go (the event, the conversation, a message): a tool's input can be megabytes, and belay reads none of it.
func sendHook(dir, agent string) error {
	id := os.Getenv("BELAY_HOLD_ID")
	if id == "" || agent == "" {
		return fmt.Errorf("hook: not in a session of a holder's")
	}
	if home := os.Getenv("BELAY_HOME"); home != "" {
		dir = home
	}
	raw, err := io.ReadAll(io.LimitReader(os.Stdin, 32<<20))
	if err != nil {
		return err
	}
	var payload map[string]any
	if err := json.Unmarshal(raw, &payload); err != nil {
		return fmt.Errorf("hook: the payload is not a JSON object: %v", err)
	}
	body := map[string]any{}
	for k, v := range payload {
		switch x := v.(type) {
		case string:
			if len(x) <= 4096 {
				body[k] = x
			}
		case float64, bool:
			body[k] = x
		}
	}
	conn, err := net.DialTimeout("unix", sockPath(dir), 2*time.Second)
	if err != nil {
		return err
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(5 * time.Second))
	req, _ := json.Marshal(map[string]any{"rid": 1, "op": "hook", "id": id, "agent": agent, "body": body})
	if _, err := conn.Write(frame(fReq, req)); err != nil {
		return err
	}
	r := bufio.NewReader(conn)
	for {
		typ, p, err := readFrame(r)
		if err != nil {
			return err
		}
		if typ != fRes {
			continue
		}
		var res struct {
			OK    bool   `json:"ok"`
			Error string `json:"error"`
		}
		json.Unmarshal(p, &res)
		if !res.OK {
			return fmt.Errorf("hook: %s", res.Error)
		}
		return nil
	}
}
