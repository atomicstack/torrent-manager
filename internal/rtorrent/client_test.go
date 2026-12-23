package rtorrent

import (
	"bytes"
	"net"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeRTorrent listens on a local tcp port and, for each connection, reads the
// scgi request body and returns whatever canned response the test asked for.
type fakeRTorrent struct {
	t        *testing.T
	ln       net.Listener
	replies  [][]byte // per-request replies, in order
	requests [][]byte // captured request bodies (xml-rpc payloads)
	mu       sync.Mutex
	idx      int
}

func newFakeRTorrent(t *testing.T, replies ...[]byte) *fakeRTorrent {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	f := &fakeRTorrent{t: t, ln: ln, replies: replies}
	go f.serve()
	t.Cleanup(func() { _ = ln.Close() })
	return f
}

func (f *fakeRTorrent) addr() string { return f.ln.Addr().String() }

func (f *fakeRTorrent) serve() {
	for {
		conn, err := f.ln.Accept()
		if err != nil {
			return
		}
		go func(c net.Conn) {
			defer c.Close()
			buf := make([]byte, 1<<20)
			n, _ := c.Read(buf)
			// strip scgi framing: skip past "<len>:<headers>,"
			data := buf[:n]
			if i := bytes.IndexByte(data, ','); i >= 0 {
				data = data[i+1:]
			}
			f.mu.Lock()
			f.requests = append(f.requests, append([]byte(nil), data...))
			i := f.idx
			f.idx++
			f.mu.Unlock()
			if i < len(f.replies) {
				_, _ = c.Write(f.replies[i])
			}
		}(conn)
	}
}

const okClientVersion = "Content-Type: text/xml\r\n\r\n<methodResponse><params><param><value><string>0.9.8</string></value></param></params></methodResponse>"

func TestClient_Ping(t *testing.T) {
	f := newFakeRTorrent(t, []byte(okClientVersion))
	c := NewClient(f.addr())
	v, err := c.Ping()
	require.NoError(t, err)
	assert.Equal(t, "0.9.8", v)
	require.Len(t, f.requests, 1)
	assert.Contains(t, string(f.requests[0]), "system.client_version")
}

func TestClient_LoadTorrent_ReturnsHash(t *testing.T) {
	// rtorrent returns "0" on load.raw_start_verbose success; we don't try to look up
	// the hash afterwards — we trust the caller's precomputed hash.
	loadOK := []byte("Content-Type: text/xml\r\n\r\n<methodResponse><params><param><value><i4>0</i4></value></param></params></methodResponse>")
	f := newFakeRTorrent(t, loadOK)

	c := NewClient(f.addr())
	hash, err := c.LoadTorrent([]byte("fake-bencoded-bytes"), "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef", "")
	require.NoError(t, err)
	assert.Equal(t, "DEADBEEFDEADBEEFDEADBEEFDEADBEEFDEADBEEF", hash) // uppercased
	require.Len(t, f.requests, 1)
	assert.Contains(t, string(f.requests[0]), "load.raw_start_verbose")
	assert.Contains(t, string(f.requests[0]), "<base64>") // bytes are base64-encoded
}

func TestClient_LoadTorrent_WithSaveDir(t *testing.T) {
	loadOK := []byte("Content-Type: text/xml\r\n\r\n<methodResponse><params><param><value><i4>0</i4></value></param></params></methodResponse>")
	f := newFakeRTorrent(t, loadOK)

	c := NewClient(f.addr())
	hash, err := c.LoadTorrent([]byte("fake-bencoded-bytes"), "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef", "/home/seedbox/t/tv/severance/season2")
	require.NoError(t, err)
	assert.Equal(t, "DEADBEEFDEADBEEFDEADBEEFDEADBEEFDEADBEEF", hash)
	require.Len(t, f.requests, 1)
	assert.Contains(t, string(f.requests[0]), "d.directory.set=&#34;/home/seedbox/t/tv/severance/season2&#34;")
}

func TestClient_GetStatus_NotFound(t *testing.T) {
	// d.name on a missing hash returns a fault.
	fault := []byte("Content-Type: text/xml\r\n\r\n<methodResponse><fault><value><struct><member><name>faultCode</name><value><i4>-501</i4></value></member><member><name>faultString</name><value><string>Could not find info-hash</string></value></member></struct></value></fault></methodResponse>")
	f := newFakeRTorrent(t, fault)
	c := NewClient(f.addr())
	_, err := c.GetStatus("deadbeefdeadbeefdeadbeefdeadbeefdeadbeef")
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrNotFound)
}

func TestClient_GetStatus_Found(t *testing.T) {
	// d.name returns the torrent name, then d.complete returns "1" for complete.
	nameReply := []byte("Content-Type: text/xml\r\n\r\n<methodResponse><params><param><value><string>Severance.S01E01.1080p</string></value></param></params></methodResponse>")
	completeReply := []byte("Content-Type: text/xml\r\n\r\n<methodResponse><params><param><value><i4>1</i4></value></param></params></methodResponse>")
	f := newFakeRTorrent(t, nameReply, completeReply)
	c := NewClient(f.addr())
	st, err := c.GetStatus("deadbeefdeadbeefdeadbeefdeadbeefdeadbeef")
	require.NoError(t, err)
	assert.Equal(t, "DEADBEEFDEADBEEFDEADBEEFDEADBEEFDEADBEEF", st.InfoHash)
	assert.Equal(t, "Severance.S01E01.1080p", st.Name)
	assert.True(t, st.Complete)
	require.Len(t, f.requests, 2)
	assert.Contains(t, string(f.requests[0]), "d.name")
	assert.Contains(t, string(f.requests[1]), "d.complete")
}

// Regression: rtorrent parses each trailing command string of
// load.raw_start_verbose with its own command parser (rpc::parse_command),
// which ends an *unquoted* argument at the first space. A save dir like
// ".../Guy Mont Spelling Bee/season3" therefore left "Mont Spelling
// Bee/season3" as trailing junk and rtorrent threw "Junk at end of input.",
// aborting the whole post-load command chain: d.directory was never applied
// (so the torrent downloaded into rtorrent's default dir) and the rc's
// addtime hook never ran (so ruTorrent showed a blank "added" column).
// Verified against rtorrent 0.9.8: unquoted throws, quoted parses.
func TestClient_LoadTorrent_SaveDirWithSpacesIsQuoted(t *testing.T) {
	loadOK := []byte("Content-Type: text/xml\r\n\r\n<methodResponse><params><param><value><i4>0</i4></value></param></params></methodResponse>")
	f := newFakeRTorrent(t, loadOK)

	c := NewClient(f.addr())
	_, err := c.LoadTorrent([]byte("b"), "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef", "/home6/atmc/t/tv/Guy Mont Spelling Bee/season3")
	require.NoError(t, err)
	require.Len(t, f.requests, 1)
	// &#34; is xml.EscapeText's rendering of the double quote that wraps the arg.
	assert.Contains(t, string(f.requests[0]),
		"d.directory.set=&#34;/home6/atmc/t/tv/Guy Mont Spelling Bee/season3&#34;")
}

func TestQuoteCommandArg(t *testing.T) {
	for _, tc := range []struct{ name, in, want string }{
		{"plain", "/t/tv/hard.quiz/season1", `"/t/tv/hard.quiz/season1"`},
		{"spaces", "/t/tv/Guy Mont Spelling Bee/season3", `"/t/tv/Guy Mont Spelling Bee/season3"`},
		{"comma", "/t/tv/foo, bar/season1", `"/t/tv/foo, bar/season1"`},
		{"apostrophe", "/t/tv/Guy Montgomery's Bee/s3", `"/t/tv/Guy Montgomery's Bee/s3"`},
		{"double quote", `/t/tv/say "hi"/s1`, `"/t/tv/say \"hi\"/s1"`},
		{"backslash", `/t/tv/back\slash/s1`, `"/t/tv/back\\slash/s1"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, quoteCommandArg(tc.in))
		})
	}
}

func TestTransfers(t *testing.T) {
	const response = "Content-Type: text/xml\r\n\r\n" + `<methodResponse><params><param><value><array><data><value><array><data>
 <value><string>abc</string></value><value><string>sample</string></value><value><string>/data</string></value>
 <value><i8>1</i8></value><value><i8>0</i8></value><value><i8>7000000000</i8></value>
 <value><i8>5000000000</i8></value><value><i8>100</i8></value><value><i8>80</i8></value>
 <value><string>1760000000&#10;</string></value><value><i8>1760000001</i8></value>
 </data></array></value></data></array></value></param></params></methodResponse>`
	f := newFakeRTorrent(t, []byte(response), []byte(okClientVersion), []byte(okClientVersion))
	c := NewClient(f.addr())
	rows, err := c.Transfers()
	require.NoError(t, err)
	require.Len(t, rows, 1)
	r := rows[0]
	assert.Equal(t, "ABC", r.Hash)
	assert.True(t, r.Running)
	assert.False(t, r.Complete)
	assert.EqualValues(t, 7000000000, r.Size)
	assert.EqualValues(t, 5000000000, r.Completed)
	assert.EqualValues(t, 100, r.Down)
	assert.EqualValues(t, 80, r.Up)
	assert.EqualValues(t, 1760000000, r.AddedAt)
	assert.EqualValues(t, 1760000001, addedAt("", "1760000001"))
	assert.Zero(t, addedAt("bad", "0"))
	require.NoError(t, c.SetRunning(r.Hash, false))
	require.NoError(t, c.SetRunning(r.Hash, true))
	f.mu.Lock()
	defer f.mu.Unlock()
	require.Len(t, f.requests, 3)
	assert.Contains(t, string(f.requests[0]), "d.multicall2")
	assert.Contains(t, string(f.requests[1]), "<methodName>d.stop</methodName>")
	assert.Contains(t, string(f.requests[2]), "<methodName>d.start</methodName>")
}

func TestRegisterTransferEvents(t *testing.T) {
	zero := []byte("Content-Type: text/xml\r\n\r\n<methodResponse><params><param><value><i4>0</i4></value></param></params></methodResponse>")
	one := bytes.Replace(zero, []byte("<i4>0"), []byte("<i4>1"), 1)
	f := newFakeRTorrent(t, zero, zero, one, one, one, one)
	c := NewClient(f.addr())
	require.Error(t, c.RegisterTransferEvents("/private/file,argument"))
	require.NoError(t, c.RegisterTransferEvents("/private/transfer.events"))
	f.mu.Lock()
	defer f.mu.Unlock()
	require.Len(t, f.requests, 6)
	assert.Contains(t, string(f.requests[0]), "method.has_key")
	assert.Contains(t, string(f.requests[1]), "method.set_key")
	assert.Contains(t, string(f.requests[1]), "event.download.finished")
	assert.Contains(t, string(f.requests[1]), "file.append=/private/transfer.events,1")
	for _, body := range f.requests[2:] {
		assert.Contains(t, string(body), "method.has_key")
	}
}
