package s3

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/config"
)

func sampleS3Config(endpoint string) config.S3Config {
	return config.S3Config{
		Endpoint:        endpoint,
		PublicURL:       endpoint + "/cnc-blog",
		Bucket:          "cnc-blog",
		ChatBucket:      "cnc-blog-chat",
		Region:          "us-east-1",
		AccessKeyID:     "AKIAIOSFODNN7EXAMPLE",
		SecretAccessKey: "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY",
	}
}

func TestHMACSHA256RFC4231(t *testing.T) {
	k1 := bytes.Repeat([]byte{0x0b}, 20)
	if d := HMACSHA256(k1, []byte("Hi There")); HexEncode(d[:]) != "b0344c61d8db38535ca8afceaf0bf12b881dc200c9833da726e9376c2e32cff7" {
		t.Fatalf("tc1 = %s", HexEncode(d[:]))
	}
	if d := HMACSHA256([]byte("Jefe"), []byte("what do ya want for nothing?")); HexEncode(d[:]) != "5bdcc146bf60754e6a042426089575c75a003f089d2739839dec58b964ec3843" {
		t.Fatalf("tc2 = %s", HexEncode(d[:]))
	}
	k6 := bytes.Repeat([]byte{0xaa}, 131)
	if d := HMACSHA256(k6, []byte("Test Using Larger Than Block-Size Key - Hash Key First")); HexEncode(d[:]) != "60e431591ee0b67f0d8a26aacbf5b77f8e0bc6213728c5140546040f0ee37f54" {
		t.Fatalf("tc6 = %s", HexEncode(d[:]))
	}
}

func TestAWSURIEncodeAndSigV4(t *testing.T) {
	if got := AWSURIEncode("blog/images/1700-hello world_~1.png", false); got != "blog/images/1700-hello%20world_~1.png" {
		t.Fatalf("got %q", got)
	}
	if got := AWSURIEncode("a/b+c%20d", true); got != "a%2Fb%2Bc%2520d" {
		t.Fatalf("got %q", got)
	}
	if got := AWSURIEncode("blog/images/ảnh.png", false); got != "blog/images/%E1%BA%A3nh.png" {
		t.Fatalf("got %q", got)
	}

	kDate := HMACSHA256([]byte("AWS4wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY"), []byte("20130524"))
	kRegion := HMACSHA256(kDate[:], []byte("us-east-1"))
	kService := HMACSHA256(kRegion[:], []byte("s3"))
	kSigning := HMACSHA256(kService[:], []byte("aws4_request"))
	if HexEncode(kSigning[:]) != "dbb893acc010964918f1fd433add87c70e8b0db6be30c1fbeafefa5ec6ba8378" {
		t.Fatalf("kSigning = %s", HexEncode(kSigning[:]))
	}

	cfg := sampleS3Config("https://s3.codeandcafe.com")
	now := time.Date(2026, 12, 15, 10, 30, 0, 0, time.UTC)
	host, basePath, err := parseEndpointHostAndBasePath(cfg.Endpoint)
	if err != nil || host != "s3.codeandcafe.com" || basePath != "" {
		t.Fatalf("parse = (%q, %q, %v)", host, basePath, err)
	}
	ct := "image/png"
	signed := SignS3Request(&cfg, host, basePath, "PUT", "cnc-blog", "blog/images/1700-my photo.png", []byte("png-bytes"), &ct, now)
	sum := sha256.Sum256([]byte("png-bytes"))
	if signed.URL != "https://s3.codeandcafe.com/cnc-blog/blog/images/1700-my%20photo.png" ||
		signed.CanonicalURI != "/cnc-blog/blog/images/1700-my%20photo.png" ||
		signed.AmzDate != "20261215T103000Z" ||
		signed.PayloadHash != HexEncode(sum[:]) {
		t.Fatalf("signed = %+v", signed)
	}
	wantPrefix := "AWS4-HMAC-SHA256 Credential=AKIAIOSFODNN7EXAMPLE/20261215/us-east-1/s3/aws4_request, SignedHeaders=content-type;host;x-amz-content-sha256;x-amz-date, Signature="
	if !strings.HasPrefix(signed.Authorization, wantPrefix) || strings.Contains(signed.Authorization, "user-agent") {
		t.Fatalf("auth = %s", signed.Authorization)
	}
	localHost, _, err := parseEndpointHostAndBasePath("http://127.0.0.1:8333")
	if err != nil || localHost != "127.0.0.1:8333" {
		t.Fatalf("localHost = (%q, %v)", localHost, err)
	}
}

func TestS3ClientRoundTripAndRange(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	responses := []string{
		"HTTP/1.1 200 OK\r\nContent-Length: 0\r\nConnection: close\r\n\r\n",
		"HTTP/1.1 200 OK\r\nContent-Type: application/pdf\r\nContent-Length: 11\r\nConnection: close\r\n\r\nhello-world",
		"HTTP/1.1 200 OK\r\nContent-Type: application/pdf\r\nContent-Length: 11\r\nETag: \"abc\"\r\nAccept-Ranges: bytes\r\nConnection: close\r\n\r\n",
		"HTTP/1.1 404 Not Found\r\nContent-Length: 0\r\nConnection: close\r\n\r\n",
		"HTTP/1.1 204 No Content\r\nConnection: close\r\n\r\n",
		"HTTP/1.1 206 Partial Content\r\nContent-Type: video/mp4\r\nContent-Length: 5\r\nContent-Range: bytes 0-4/11\r\nAccept-Ranges: bytes\r\nConnection: close\r\n\r\nhello",
		"HTTP/1.1 416 Range Not Satisfiable\r\nContent-Range: bytes */11\r\nContent-Length: 0\r\nConnection: close\r\n\r\n",
	}

	capturedCh := make(chan []string, 1)
	go func() {
		captured := make([]string, 0, len(responses))
		for _, resp := range responses {
			conn, aErr := ln.Accept()
			if aErr != nil {
				break
			}
			buf := make([]byte, 4096)
			n, _ := conn.Read(buf)
			captured = append(captured, string(buf[:n]))
			_, _ = conn.Write([]byte(resp))
			_ = conn.Close()
		}
		capturedCh <- captured
	}()

	cfg := sampleS3Config("http://" + ln.Addr().String())
	client, err := NewS3Client(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(fmt.Sprintf("%s", client), "[REDACTED]") || strings.Contains(fmt.Sprintf("%s", client), "wJalrXUtnFEMI") {
		t.Fatalf("redaction failed: %s", client)
	}
	ctx := context.Background()

	if err := client.PutObject(ctx, client.ChatBucket(), "chat/conv-1/att-1/hello file.pdf", []byte("hello-world"), "application/pdf"); err != nil {
		t.Fatalf("PutObject: %v", err)
	}
	stream, err := client.GetObjectStream(ctx, client.ChatBucket(), "chat/conv-1/att-1/hello file.pdf")
	if err != nil {
		t.Fatalf("GetObjectStream: %v", err)
	}
	data, _ := io.ReadAll(stream.Body)
	_ = stream.Body.Close()
	if string(data) != "hello-world" || stream.ContentLength == nil || *stream.ContentLength != 11 {
		t.Fatalf("stream = %q len=%v", data, stream.ContentLength)
	}
	head, err := client.HeadObject(ctx, client.ChatBucket(), "chat/conv-1/att-1/hello file.pdf")
	if err != nil || head.ETag == nil || *head.ETag != `"abc"` {
		t.Fatalf("head = (%+v, %v)", head, err)
	}
	if _, err := client.GetObjectStream(ctx, client.ChatBucket(), "chat/conv-1/att-1/missing.pdf"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound, got %v", err)
	}
	if err := client.DeleteObject(ctx, client.ChatBucket(), "chat/conv-1/att-1/hello file.pdf"); err != nil {
		t.Fatalf("DeleteObject: %v", err)
	}
	r1 := "bytes=0-4"
	partial, err := client.GetObjectWithRange(ctx, client.ChatBucket(), "chat/conv-1/att-2/clip.mp4", &r1)
	if err != nil || partial.Status != http.StatusPartialContent || partial.ContentRange == nil || *partial.ContentRange != "bytes 0-4/11" {
		t.Fatalf("partial = (%+v, %v)", partial, err)
	}
	pBytes, _ := io.ReadAll(partial.Body)
	_ = partial.Body.Close()
	if string(pBytes) != "hello" {
		t.Fatalf("pBytes = %q", pBytes)
	}
	r2 := "bytes=999-"
	_, err = client.GetObjectWithRange(ctx, client.ChatBucket(), "chat/conv-1/att-2/clip.mp4", &r2)
	var rErr *RangeNotSatisfiableError
	if !errors.As(err, &rErr) || rErr.ContentRange == nil || *rErr.ContentRange != "bytes */11" {
		t.Fatalf("expected 416, got %v", err)
	}

	reqs := <-capturedCh
	if len(reqs) != len(responses) {
		t.Fatalf("captured %d reqs, want %d", len(reqs), len(responses))
	}
	for i, req := range reqs {
		lower := strings.ToLower(req)
		if !strings.Contains(lower, "user-agent: cnc-blog-api/1.0") {
			t.Errorf("req[%d] missing User-Agent:\n%s", i, req)
		}
		if strings.Contains(lower, "user-agent;") || strings.Contains(lower, ";user-agent") || strings.Contains(lower, "signedheaders=user-agent") {
			t.Errorf("req[%d] must exclude user-agent from SignedHeaders:\n%s", i, req)
		}
	}
	if !strings.HasPrefix(reqs[0], "PUT /cnc-blog-chat/chat/conv-1/att-1/hello%20file.pdf HTTP/1.1") {
		t.Errorf("reqs[0] line = %s", reqs[0])
	}
	if !strings.Contains(strings.ToLower(reqs[0]), "signedheaders=content-type;host;x-amz-content-sha256;x-amz-date") {
		t.Errorf("reqs[0] signedheaders:\n%s", reqs[0])
	}
	if !strings.Contains(strings.ToLower(reqs[5]), "range: bytes=0-4") {
		t.Errorf("reqs[5] missing range:\n%s", reqs[5])
	}
}

func TestPutObjectWithCacheControlSignsAndSendsImmutableHeader(t *testing.T) {
	cfg := sampleS3Config("https://s3.codeandcafe.com")
	now := time.Date(2026, 12, 15, 10, 30, 0, 0, time.UTC)
	host, basePath, err := parseEndpointHostAndBasePath(cfg.Endpoint)
	if err != nil {
		t.Fatal(err)
	}
	ct := "image/jpeg"
	cc := CacheControlImmutable
	signed := SignS3RequestWithCacheControl(&cfg, host, basePath, "PUT", "cnc-blog", "blog/images/1700-avatar.jpg", []byte("jpg"), &ct, &cc, now)
	wantPrefix := "AWS4-HMAC-SHA256 Credential=AKIAIOSFODNN7EXAMPLE/20261215/us-east-1/s3/aws4_request, SignedHeaders=cache-control;content-type;host;x-amz-content-sha256;x-amz-date, Signature="
	if !strings.HasPrefix(signed.Authorization, wantPrefix) || strings.Contains(signed.Authorization, "user-agent") {
		t.Fatalf("unexpected SigV4 Authorization with Cache-Control: %s", signed.Authorization)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	capturedCh := make(chan string, 1)
	go func() {
		conn, aErr := ln.Accept()
		if aErr != nil {
			capturedCh <- ""
			return
		}
		buf := make([]byte, 4096)
		n, _ := conn.Read(buf)
		capturedCh <- string(buf[:n])
		_, _ = conn.Write([]byte("HTTP/1.1 200 OK\r\nContent-Length: 0\r\nConnection: close\r\n\r\n"))
		_ = conn.Close()
	}()

	client, err := NewS3Client(sampleS3Config("http://" + ln.Addr().String()))
	if err != nil {
		t.Fatal(err)
	}
	if err := client.PutObjectWithCacheControl(context.Background(), client.BlogBucket(), "blog/images/1700-avatar.jpg", []byte("jpg"), "image/jpeg", CacheControlImmutable); err != nil {
		t.Fatalf("PutObjectWithCacheControl: %v", err)
	}
	reqWire := strings.ToLower(<-capturedCh)
	if !strings.Contains(reqWire, "cache-control: public, max-age=31536000, immutable") {
		t.Fatalf("missing Cache-Control header on wire:\n%s", reqWire)
	}
	if !strings.Contains(reqWire, "signedheaders=cache-control;content-type;host;x-amz-content-sha256;x-amz-date") {
		t.Fatalf("missing cache-control in SignedHeaders:\n%s", reqWire)
	}
}

func TestPutObjectReaderWithCacheControlStreamsUnsignedPayload(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	payload := bytes.Repeat([]byte("stream-chunk-0123456789abcdef"), 1024)
	type captured struct {
		raw string
	}
	capturedCh := make(chan captured, 1)
	go func() {
		conn, aErr := ln.Accept()
		if aErr != nil {
			capturedCh <- captured{}
			return
		}
		var buf bytes.Buffer
		tmp := make([]byte, 4096)
		_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
		for {
			n, rErr := conn.Read(tmp)
			if n > 0 {
				buf.Write(tmp[:n])
				if idx := bytes.Index(buf.Bytes(), []byte("\r\n\r\n")); idx >= 0 && buf.Len() >= idx+4+len(payload) {
					break
				}
			}
			if rErr != nil {
				break
			}
		}
		_, _ = conn.Write([]byte("HTTP/1.1 200 OK\r\nContent-Length: 0\r\nConnection: close\r\n\r\n"))
		_ = conn.Close()
		capturedCh <- captured{raw: buf.String()}
	}()

	client, err := NewS3Client(sampleS3Config("http://" + ln.Addr().String()))
	if err != nil {
		t.Fatal(err)
	}
	reader := bytes.NewReader(payload)
	if err := client.PutObjectReaderWithCacheControl(
		context.Background(),
		client.ChatBucket(),
		"chat/conv-1/att-1/video.mp4",
		reader,
		int64(len(payload)),
		"video/mp4",
		CacheControlImmutable,
	); err != nil {
		t.Fatalf("PutObjectReaderWithCacheControl: %v", err)
	}

	got := (<-capturedCh).raw
	lower := strings.ToLower(got)
	if !strings.Contains(lower, "x-amz-content-sha256: unsigned-payload") {
		t.Fatalf("expected UNSIGNED-PAYLOAD header, got:\n%s", got[:min(len(got), 512)])
	}
	if !strings.Contains(lower, fmt.Sprintf("content-length: %d", len(payload))) {
		t.Fatalf("expected exact Content-Length=%d, got:\n%s", len(payload), got[:min(len(got), 512)])
	}
	if !strings.HasSuffix(got, string(payload)) {
		t.Fatalf("streamed body mismatch (wireLen=%d, payloadLen=%d)", len(got), len(payload))
	}
}
