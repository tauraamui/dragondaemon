// Package rtsp is a minimal RTSP/RTP client for IP cameras: TCP-interleaved
// transport, Basic/Digest auth, and H.264 depacketisation into whole access
// units. No decoding: frames come out exactly as the camera encoded them.
package rtsp

import (
	"bufio"
	"crypto/md5"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// AccessUnit is one complete video frame in Annex-B format.
type AccessUnit struct {
	RTPTime uint32
	Key     bool   // contains an IDR slice; SPS/PPS are prepended
	Data    []byte // Annex-B: 00 00 00 01 NAL ...
}

type Client struct {
	URL       *url.URL
	Timeout   time.Duration
	conn      net.Conn
	br        *bufio.Reader
	wmu       sync.Mutex
	cseq      int
	session   string
	auth      *authState
	SPS, PPS  []byte
	Codec     string // "H264" or "H265"
	channel   byte   // interleaved channel carrying video RTP
	keepAlive time.Duration
}

type authState struct {
	digest     bool
	realm      string
	nonce      string
	opaque     string
	qop        string
	nc         int
	user, pass string
}

// Dial connects, negotiates the video track and starts playback.
func Dial(rawURL string) (*Client, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, err
	}
	host := u.Host
	if u.Port() == "" {
		host += ":554"
	}
	conn, err := net.DialTimeout("tcp", host, 10*time.Second)
	if err != nil {
		return nil, err
	}
	c := &Client{URL: u, Timeout: 10 * time.Second, conn: conn, br: bufio.NewReaderSize(conn, 1<<20), keepAlive: 30 * time.Second}
	if err := c.setup(); err != nil {
		conn.Close()
		return nil, err
	}
	return c, nil
}

func (c *Client) Close() error {
	c.wmu.Lock()
	if c.session != "" {
		_ = c.writeRequest("TEARDOWN", c.baseURL(), nil)
	}
	c.wmu.Unlock()
	return c.conn.Close()
}

func (c *Client) baseURL() string {
	u := *c.URL
	u.User = nil
	return u.String()
}

func (c *Client) setup() error {
	if _, err := c.do("OPTIONS", c.baseURL(), nil); err != nil {
		return err
	}
	res, err := c.do("DESCRIBE", c.baseURL(), map[string]string{"Accept": "application/sdp"})
	if err != nil {
		return err
	}
	base := res.header["content-base"]
	if base == "" {
		base = c.baseURL()
	}
	track, err := c.parseSDP(string(res.body), base)
	if err != nil {
		return err
	}
	if c.Codec != "" && c.Codec != "H264" {
		return fmt.Errorf("rtsp: codec %s not supported yet", c.Codec)
	}
	c.channel = 0
	res, err = c.do("SETUP", track, map[string]string{"Transport": "RTP/AVP/TCP;unicast;interleaved=0-1"})
	if err != nil {
		return err
	}
	sess := res.header["session"]
	if i := strings.IndexByte(sess, ';'); i >= 0 {
		if t := strings.TrimPrefix(strings.TrimSpace(sess[i+1:]), "timeout="); t != sess[i+1:] {
			if n, err := strconv.Atoi(t); err == nil && n > 5 {
				c.keepAlive = time.Duration(n/2) * time.Second
			}
		}
		sess = sess[:i]
	}
	c.session = strings.TrimSpace(sess)
	if tr := res.header["transport"]; strings.Contains(tr, "interleaved=") {
		v := tr[strings.Index(tr, "interleaved=")+len("interleaved="):]
		if n, err := strconv.Atoi(strings.SplitN(v, "-", 2)[0]); err == nil {
			c.channel = byte(n)
		}
	}
	_, err = c.do("PLAY", c.baseURL(), map[string]string{"Range": "npt=0.000-"})
	return err
}

// parseSDP picks the first video track and returns its control URL.
func (c *Client) parseSDP(sdp, base string) (string, error) {
	var inVideo bool
	var control string
	for _, line := range strings.Split(sdp, "\n") {
		line = strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(line, "m="):
			if inVideo && control != "" {
				return resolveControl(base, control), nil
			}
			inVideo = strings.HasPrefix(line, "m=video")
			control = ""
		case !inVideo:
		case strings.HasPrefix(line, "a=rtpmap:"):
			f := strings.Fields(line)
			if len(f) > 1 {
				c.Codec = strings.ToUpper(strings.SplitN(f[1], "/", 2)[0])
			}
		case strings.HasPrefix(line, "a=fmtp:"):
			for _, kv := range strings.Split(line[strings.IndexByte(line, ' ')+1:], ";") {
				kv = strings.TrimSpace(kv)
				if strings.HasPrefix(kv, "sprop-parameter-sets=") {
					for i, p := range strings.Split(strings.TrimPrefix(kv, "sprop-parameter-sets="), ",") {
						b, err := base64.StdEncoding.DecodeString(p)
						if err != nil {
							continue
						}
						if i == 0 {
							c.SPS = b
						} else {
							c.PPS = b
						}
					}
				}
			}
		case strings.HasPrefix(line, "a=control:"):
			control = strings.TrimPrefix(line, "a=control:")
		}
	}
	if inVideo && control != "" {
		return resolveControl(base, control), nil
	}
	if c.Codec != "" && c.Codec != "H264" {
		return "", fmt.Errorf("rtsp: codec %s not supported yet", c.Codec)
	}
	return "", errors.New("rtsp: no video track in SDP")
}

func resolveControl(base, control string) string {
	if strings.HasPrefix(control, "rtsp://") || control == "*" {
		if control == "*" {
			return base
		}
		return control
	}
	if !strings.HasSuffix(base, "/") {
		base += "/"
	}
	return base + control
}

type response struct {
	status int
	header map[string]string
	body   []byte
}

func (c *Client) do(method, uri string, hdr map[string]string) (*response, error) {
	for attempt := 0; attempt < 2; attempt++ {
		c.wmu.Lock()
		err := c.writeRequest(method, uri, hdr)
		c.wmu.Unlock()
		if err != nil {
			return nil, err
		}
		res, err := c.readResponse()
		if err != nil {
			return nil, err
		}
		if res.status == 401 && attempt == 0 && c.URL.User != nil {
			c.auth = parseAuth(res.header["www-authenticate"], c.URL.User)
			if c.auth == nil {
				return nil, errors.New("rtsp: unsupported auth challenge")
			}
			continue
		}
		if res.status != 200 {
			return nil, fmt.Errorf("rtsp: %s: status %d", method, res.status)
		}
		return res, nil
	}
	return nil, fmt.Errorf("rtsp: %s: unauthorized", method)
}

func (c *Client) writeRequest(method, uri string, hdr map[string]string) error {
	c.cseq++
	var b strings.Builder
	fmt.Fprintf(&b, "%s %s RTSP/1.0\r\nCSeq: %d\r\nUser-Agent: dragondaemon-tsv\r\n", method, uri, c.cseq)
	if c.session != "" {
		fmt.Fprintf(&b, "Session: %s\r\n", c.session)
	}
	if c.auth != nil {
		fmt.Fprintf(&b, "Authorization: %s\r\n", c.auth.header(method, uri))
	}
	for k, v := range hdr {
		fmt.Fprintf(&b, "%s: %s\r\n", k, v)
	}
	b.WriteString("\r\n")
	c.conn.SetWriteDeadline(time.Now().Add(c.Timeout))
	_, err := io.WriteString(c.conn, b.String())
	return err
}

// readResponse reads an RTSP response, skipping interleaved packets that
// arrive before it.
func (c *Client) readResponse() (*response, error) {
	for {
		c.conn.SetReadDeadline(time.Now().Add(c.Timeout))
		b, err := c.br.Peek(1)
		if err != nil {
			return nil, err
		}
		if b[0] == '$' {
			if _, _, err := c.readInterleaved(); err != nil {
				return nil, err
			}
			continue
		}
		return c.readResponseBody()
	}
}

func (c *Client) readResponseBody() (*response, error) {
	line, err := c.br.ReadString('\n')
	if err != nil {
		return nil, err
	}
	f := strings.Fields(line)
	if len(f) < 2 || !strings.HasPrefix(f[0], "RTSP/") {
		return nil, fmt.Errorf("rtsp: bad status line %q", strings.TrimSpace(line))
	}
	status, _ := strconv.Atoi(f[1])
	res := &response{status: status, header: map[string]string{}}
	for {
		l, err := c.br.ReadString('\n')
		if err != nil {
			return nil, err
		}
		l = strings.TrimRight(l, "\r\n")
		if l == "" {
			break
		}
		if i := strings.IndexByte(l, ':'); i > 0 {
			k := strings.ToLower(strings.TrimSpace(l[:i]))
			v := strings.TrimSpace(l[i+1:])
			if k == "www-authenticate" && res.header[k] != "" && !strings.HasPrefix(v, "Digest") {
				continue // prefer Digest when offered alongside Basic
			}
			res.header[k] = v
		}
	}
	if n, _ := strconv.Atoi(res.header["content-length"]); n > 0 {
		res.body = make([]byte, n)
		if _, err := io.ReadFull(c.br, res.body); err != nil {
			return nil, err
		}
	}
	return res, nil
}

func (c *Client) readInterleaved() (byte, []byte, error) {
	var h [4]byte
	if _, err := io.ReadFull(c.br, h[:]); err != nil {
		return 0, nil, err
	}
	n := binary.BigEndian.Uint16(h[2:])
	p := make([]byte, n)
	if _, err := io.ReadFull(c.br, p); err != nil {
		return 0, nil, err
	}
	return h[1], p, nil
}

// ReadAccessUnits streams video frames to fn until an error occurs or fn
// returns one. It sends keep-alives so the camera does not drop the session.
func (c *Client) ReadAccessUnits(fn func(AccessUnit) error) error {
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		t := time.NewTicker(c.keepAlive)
		defer t.Stop()
		for {
			select {
			case <-stop:
				return
			case <-t.C:
				c.wmu.Lock()
				_ = c.writeRequest("GET_PARAMETER", c.baseURL(), nil)
				c.wmu.Unlock()
			}
		}
	}()
	d := &H264Depacketizer{SPS: c.SPS, PPS: c.PPS}
	for {
		c.conn.SetReadDeadline(time.Now().Add(c.Timeout))
		b, err := c.br.Peek(1)
		if err != nil {
			return err
		}
		if b[0] != '$' {
			// Keep-alive response or server message.
			if _, err := c.readResponseBody(); err != nil {
				return err
			}
			continue
		}
		ch, pkt, err := c.readInterleaved()
		if err != nil {
			return err
		}
		if ch != c.channel {
			continue // RTCP or another track
		}
		p, err := ParseRTP(pkt)
		if err != nil {
			continue
		}
		for _, au := range d.Push(p) {
			if err := fn(au); err != nil {
				return err
			}
		}
	}
}

func parseAuth(h string, user *url.Userinfo) *authState {
	pass, _ := user.Password()
	a := &authState{user: user.Username(), pass: pass}
	switch {
	case strings.HasPrefix(h, "Basic"):
		return a
	case strings.HasPrefix(h, "Digest"):
		a.digest = true
		for _, kv := range splitParams(strings.TrimPrefix(h, "Digest")) {
			switch kv[0] {
			case "realm":
				a.realm = kv[1]
			case "nonce":
				a.nonce = kv[1]
			case "opaque":
				a.opaque = kv[1]
			case "qop":
				if strings.Contains(kv[1], "auth") {
					a.qop = "auth"
				}
			}
		}
		return a
	}
	return nil
}

func splitParams(s string) [][2]string {
	var out [][2]string
	for _, part := range strings.Split(s, ",") {
		i := strings.IndexByte(part, '=')
		if i < 0 {
			continue
		}
		out = append(out, [2]string{strings.TrimSpace(part[:i]), strings.Trim(strings.TrimSpace(part[i+1:]), `"`)})
	}
	return out
}

func md5hex(s string) string {
	h := md5.Sum([]byte(s))
	return hex.EncodeToString(h[:])
}

func (a *authState) header(method, uri string) string {
	if !a.digest {
		return "Basic " + base64.StdEncoding.EncodeToString([]byte(a.user+":"+a.pass))
	}
	ha1 := md5hex(a.user + ":" + a.realm + ":" + a.pass)
	ha2 := md5hex(method + ":" + uri)
	h := fmt.Sprintf(`Digest username="%s", realm="%s", nonce="%s", uri="%s"`, a.user, a.realm, a.nonce, uri)
	if a.qop == "auth" {
		a.nc++
		nc := fmt.Sprintf("%08x", a.nc)
		cnonce := md5hex(strconv.FormatInt(time.Now().UnixNano(), 10))[:16]
		resp := md5hex(ha1 + ":" + a.nonce + ":" + nc + ":" + cnonce + ":auth:" + ha2)
		h += fmt.Sprintf(`, qop=auth, nc=%s, cnonce="%s", response="%s"`, nc, cnonce, resp)
	} else {
		h += fmt.Sprintf(`, response="%s"`, md5hex(ha1+":"+a.nonce+":"+ha2))
	}
	if a.opaque != "" {
		h += fmt.Sprintf(`, opaque="%s"`, a.opaque)
	}
	return h
}
