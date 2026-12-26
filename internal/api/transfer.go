package api

import (
	"bufio"
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"hash"
	"hash/crc32"
	"hash/crc64"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

const (
	unsignedTrailerPayload = "STREAMING-UNSIGNED-PAYLOAD-TRAILER"
	signedPayload          = "STREAMING-AWS4-HMAC-SHA256-PAYLOAD"
	signedTrailerPayload   = "STREAMING-AWS4-HMAC-SHA256-PAYLOAD-TRAILER"
	emptySHA256            = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
	maxStreamedUpload      = 5 << 30
	maxTrailerBlock        = 64 << 10
)

var nvmeTable = crc64.MakeTable(0x9a6c9329ac4bc9b5)

// A streaming upload is fully validated before publishing its seekable, decoded
// body. Ordinary uploads retain the original reader and do not touch disk.
type uploadPayload struct {
	body            io.ReadCloser
	length          int64
	contentEncoding string
	checksumName    string
	checksumValue   string
	cleanup         func()
}

type uploadPayloadError struct{ code, message string }

// streamingSignature carries the verified request signing material needed to
// validate the per-chunk and trailer signatures of signed aws-chunked uploads.
type streamingSignature struct {
	signingKey    []byte
	seedSignature string
	amzDate       string
	scope         string
	verify        bool
}

func (h *S3Handler) prepareUploadPayload(r *http.Request) (uploadPayload, *uploadPayloadError) {
	accessKey, secretKey := h.credentials()
	return prepareUploadPayloadWithAuth(r, accessKey, secretKey, h.authRequired())
}

func prepareUploadPayload(r *http.Request, accessKey, secretKey string) (uploadPayload, *uploadPayloadError) {
	return prepareUploadPayloadWithAuth(r, accessKey, secretKey, true)
}

func prepareUploadPayloadWithAuth(r *http.Request, accessKey, secretKey string, verify bool) (uploadPayload, *uploadPayloadError) {
	invalid := &uploadPayloadError{"InvalidRequest", "Invalid aws-chunked payload or trailer"}
	payload := uploadPayload{body: r.Body, length: r.ContentLength, contentEncoding: r.Header.Get("Content-Encoding"), cleanup: func() {}}
	var encodings []string
	awsChunked := 0
	for _, header := range r.Header.Values("Content-Encoding") {
		for _, value := range strings.Split(header, ",") {
			value = strings.TrimSpace(value)
			if strings.EqualFold(value, "aws-chunked") {
				awsChunked++
			} else if value != "" {
				encodings = append(encodings, value)
			}
		}
	}
	modes := r.Header.Values("X-Amz-Content-Sha256")
	streaming := false
	for _, mode := range modes {
		streaming = streaming || strings.Contains(strings.ToUpper(mode), "STREAMING-")
	}
	trailers := r.Header.Values("X-Amz-Trailer")
	decodedLengths := r.Header.Values("X-Amz-Decoded-Content-Length")
	if !streaming && awsChunked == 0 && len(trailers) == 0 && len(decodedLengths) == 0 {
		if payload.length < 0 {
			return uploadPayload{}, &uploadPayloadError{"MissingContentLength", "Content-Length header is required"}
		}
		return payload, nil
	}
	if len(modes) != 1 || len(decodedLengths) != 1 || len(r.Trailer) != 0 {
		return uploadPayload{}, invalid
	}
	mode := strings.TrimSpace(modes[0])
	signed := false
	trailerMode := false
	switch mode {
	case unsignedTrailerPayload:
		trailerMode = true
		if awsChunked != 1 || len(trailers) != 1 {
			return uploadPayload{}, invalid
		}
	case signedPayload:
		signed = true
		if awsChunked > 1 || len(trailers) != 0 {
			return uploadPayload{}, invalid
		}
	case signedTrailerPayload:
		signed = true
		trailerMode = true
		if awsChunked > 1 || len(trailers) != 1 {
			return uploadPayload{}, invalid
		}
	default:
		return uploadPayload{}, invalid
	}
	length, err := strconv.ParseUint(decodedLengths[0], 10, 64)
	if err != nil {
		return uploadPayload{}, invalid
	}
	if length > maxStreamedUpload {
		return uploadPayload{}, &uploadPayloadError{"EntityTooLarge", "Decoded upload exceeds the 5 GiB limit"}
	}
	if r.Body == nil {
		return uploadPayload{}, invalid
	}
	var name string
	var checksum hash.Hash
	if trailerMode {
		name = strings.ToLower(strings.TrimSpace(trailers[0]))
		checksum = trailerChecksum(name)
		if checksum == nil {
			return uploadPayload{}, invalid
		}
		for _, header := range []string{"X-Amz-Sdk-Checksum-Algorithm", "X-Amz-Checksum-Algorithm"} {
			if algorithms := r.Header.Values(header); len(algorithms) != 0 {
				if len(algorithms) != 1 || !strings.EqualFold("x-amz-checksum-"+algorithms[0], name) {
					return uploadPayload{}, invalid
				}
			}
		}
	}
	// A checksum supplied as a regular header is not covered by the trailer
	// validation path and must not be silently ignored.
	for header := range r.Header {
		if trailerChecksum(strings.ToLower(header)) != nil {
			return uploadPayload{}, invalid
		}
	}

	var sign *streamingSignature
	if signed {
		var failure *uploadPayloadError
		sign, failure = parseStreamingSignature(r, accessKey, secretKey, verify)
		if failure != nil {
			return uploadPayload{}, failure
		}
	}
	file, err := os.CreateTemp("", "s3-balance-upload-*")
	if err != nil {
		return uploadPayload{}, &uploadPayloadError{"InternalError", "Failed to create upload spool"}
	}
	cleanup := func() {
		file.Close()
		os.Remove(file.Name())
	}
	var value string
	var failure *uploadPayloadError
	if signed {
		value, failure = decodeSignedUploadStream(r.Context(), r.Body, file, int64(length), name, checksum, sign, trailerMode)
	} else {
		value, failure = decodeUploadStream(r.Context(), r.Body, file, int64(length), name, checksum)
	}
	if failure != nil {
		cleanup()
		return uploadPayload{}, failure
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		cleanup()
		return uploadPayload{}, &uploadPayloadError{"InternalError", "Failed to rewind upload spool"}
	}
	return uploadPayload{file, int64(length), strings.Join(encodings, ", "), name, value, cleanup}, nil
}

func parseStreamingSignature(r *http.Request, accessKey, secretKey string, verify bool) (*streamingSignature, *uploadPayloadError) {
	invalid := &uploadPayloadError{"InvalidRequest", "Invalid streaming signature"}
	const prefix = "AWS4-HMAC-SHA256 "
	auth := strings.TrimSpace(r.Header.Get("Authorization"))
	if auth == "" && !verify {
		return &streamingSignature{verify: false}, nil
	}
	if !strings.HasPrefix(auth, prefix) {
		return nil, invalid
	}
	var credential, signature string
	for _, part := range strings.Split(strings.TrimPrefix(auth, prefix), ",") {
		key, value, ok := strings.Cut(strings.TrimSpace(part), "=")
		if !ok {
			return nil, invalid
		}
		value = strings.Trim(strings.TrimSpace(value), `"`)
		switch strings.TrimSpace(key) {
		case "Credential":
			credential = value
		case "Signature":
			signature = value
		}
	}
	if credential == "" || signature == "" {
		return nil, invalid
	}
	parts := strings.Split(credential, "/")
	if len(parts) != 5 || parts[0] == "" || parts[1] == "" || parts[2] == "" || parts[3] != "s3" || parts[4] != "aws4_request" {
		return nil, invalid
	}
	if verify {
		if accessKey != "" && parts[0] != accessKey {
			return nil, &uploadPayloadError{"SignatureDoesNotMatch", "Streaming credential does not match the configured access key"}
		}
		if secretKey == "" {
			return nil, &uploadPayloadError{"SignatureDoesNotMatch", "Streaming signature cannot be verified"}
		}
	}
	amzDate := strings.TrimSpace(r.Header.Get("X-Amz-Date"))
	if _, err := time.Parse("20060102T150405Z", amzDate); err != nil || !strings.HasPrefix(amzDate, parts[1]) {
		return nil, invalid
	}
	if len(signature) != 64 || strings.Trim(signature, "0123456789abcdefABCDEF") != "" {
		return nil, invalid
	}
	sign := &streamingSignature{
		seedSignature: strings.ToLower(signature),
		amzDate:       amzDate,
		scope:         strings.Join(parts[1:], "/"),
		verify:        verify,
	}
	if verify {
		sign.signingKey = deriveStreamingKey(secretKey, parts[1], parts[2], parts[3])
	}
	return sign, nil
}

func deriveStreamingKey(secret, date, region, service string) []byte {
	dateKey := streamingHMAC([]byte("AWS4"+secret), date)
	regionKey := streamingHMAC(dateKey, region)
	serviceKey := streamingHMAC(regionKey, service)
	return streamingHMAC(serviceKey, "aws4_request")
}

func streamingHMAC(key []byte, data string) []byte {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(data))
	return mac.Sum(nil)
}

func streamingHMACHex(key []byte, data string) string {
	return hex.EncodeToString(streamingHMAC(key, data))
}

func signedChunkSignature(sign *streamingSignature, previous string, chunkHash []byte) string {
	stringToSign := strings.Join([]string{
		"AWS4-HMAC-SHA256-PAYLOAD",
		sign.amzDate,
		sign.scope,
		previous,
		emptySHA256,
		hex.EncodeToString(chunkHash),
	}, "\n")
	return streamingHMACHex(sign.signingKey, stringToSign)
}

func signedTrailerSignature(sign *streamingSignature, previous string, trailerHash []byte) string {
	stringToSign := strings.Join([]string{
		"AWS4-HMAC-SHA256-TRAILER",
		sign.amzDate,
		sign.scope,
		previous,
		hex.EncodeToString(trailerHash),
	}, "\n")
	return streamingHMACHex(sign.signingKey, stringToSign)
}

func equalStreamingSignature(provided, expected string) bool {
	if len(provided) != 64 || len(expected) != 64 {
		return false
	}
	providedBytes, err := hex.DecodeString(provided)
	if err != nil {
		return false
	}
	expectedBytes, err := hex.DecodeString(expected)
	if err != nil {
		return false
	}
	return hmac.Equal(providedBytes, expectedBytes)
}

func decodeChecksumValue(value string, checksum hash.Hash) ([]byte, bool) {
	decoded, err := base64.StdEncoding.Strict().DecodeString(value)
	if err != nil || len(decoded) != checksum.Size() || base64.StdEncoding.EncodeToString(decoded) != value {
		return nil, false
	}
	return decoded, true
}

func decodeSignedUploadStream(ctx context.Context, body io.Reader, dst io.Writer, length int64, name string, checksum hash.Hash, sign *streamingSignature, trailerMode bool) (string, *uploadPayloadError) {
	invalid := &uploadPayloadError{"InvalidRequest", "Invalid aws-chunked payload or trailer"}
	lengthMismatch := &uploadPayloadError{"InvalidRequest", "Decoded payload does not match x-amz-decoded-content-length"}
	badSignature := &uploadPayloadError{"SignatureDoesNotMatch", "Streaming chunk signature does not match"}
	r := bufio.NewReaderSize(body, 256)
	buffer := make([]byte, 32<<10)
	remaining := uint64(length)
	previous := sign.seedSignature
	for {
		if ctx.Err() != nil {
			return "", invalid
		}
		line, ok := readUploadLine(r)
		if !ok {
			return "", invalid
		}
		sizeText, extension, found := strings.Cut(line, ";")
		if !found || len(sizeText) == 0 || len(sizeText) > 16 || strings.Trim(sizeText, "0123456789abcdefABCDEF") != "" {
			return "", invalid
		}
		const signaturePrefix = "chunk-signature="
		if !strings.HasPrefix(extension, signaturePrefix) {
			return "", invalid
		}
		provided := strings.ToLower(strings.TrimPrefix(extension, signaturePrefix))
		if len(provided) != 64 || strings.Trim(provided, "0123456789abcdef") != "" {
			return "", invalid
		}
		size, err := strconv.ParseUint(sizeText, 16, 64)
		if err != nil {
			return "", invalid
		}
		if size > remaining {
			return "", lengthMismatch
		}
		if size == 0 {
			if sign.verify {
				chunkHash := sha256.Sum256(nil)
				expected := signedChunkSignature(sign, previous, chunkHash[:])
				if !equalStreamingSignature(provided, expected) {
					return "", badSignature
				}
				previous = expected
			} else {
				previous = provided
			}
			if remaining != 0 {
				return "", lengthMismatch
			}
			if trailerMode {
				return readSignedTrailers(r, name, checksum, sign, previous)
			}
			if line, ok := readUploadLine(r); !ok || line != "" {
				return "", invalid
			}
			if _, err := r.ReadByte(); err != io.EOF {
				return "", invalid
			}
			return "", nil
		}
		remaining -= size
		chunkHash := sha256.New()
		for size > 0 {
			if ctx.Err() != nil {
				return "", invalid
			}
			n := min(size, uint64(len(buffer)))
			chunk := buffer[:n]
			if _, err := io.ReadFull(r, chunk); err != nil {
				return "", invalid
			}
			if written, err := dst.Write(chunk); err != nil || written != len(chunk) {
				return "", &uploadPayloadError{"InternalError", "Failed to write upload spool"}
			}
			if checksum != nil {
				checksum.Write(chunk)
			}
			chunkHash.Write(chunk)
			size -= n
		}
		if line, ok := readUploadLine(r); !ok || line != "" {
			return "", invalid
		}
		if sign.verify {
			expected := signedChunkSignature(sign, previous, chunkHash.Sum(nil))
			if !equalStreamingSignature(provided, expected) {
				return "", badSignature
			}
			previous = expected
		} else {
			previous = provided
		}
	}
}

func readSignedTrailers(r *bufio.Reader, name string, checksum hash.Hash, sign *streamingSignature, previous string) (string, *uploadPayloadError) {
	invalid := &uploadPayloadError{"InvalidRequest", "Invalid aws-chunked payload or trailer"}
	badSignature := &uploadPayloadError{"SignatureDoesNotMatch", "Streaming trailer signature does not match"}
	var block bytes.Buffer
	for {
		c, err := r.ReadByte()
		if err != nil {
			return "", invalid
		}
		if c == '\r' {
			next, err := r.ReadByte()
			if err != nil || next != '\n' {
				return "", invalid
			}
			break
		}
		if block.Len() >= maxTrailerBlock {
			return "", invalid
		}
		block.WriteByte(c)
	}
	trailerBlock := block.String()
	hashedBlock := trailerBlock
	if !strings.HasSuffix(hashedBlock, "\n") {
		hashedBlock += "\n"
	}
	var signatureLine bytes.Buffer
	for {
		c, err := r.ReadByte()
		if err != nil {
			return "", invalid
		}
		if c == '\r' {
			var tail [3]byte
			if _, err := io.ReadFull(r, tail[:]); err != nil || string(tail[:]) != "\n\r\n" {
				return "", invalid
			}
			break
		}
		if signatureLine.Len() >= maxTrailerBlock {
			return "", invalid
		}
		signatureLine.WriteByte(c)
	}
	const signaturePrefix = "x-amz-trailer-signature:"
	line := signatureLine.String()
	if !strings.HasPrefix(line, signaturePrefix) {
		return "", invalid
	}
	provided := strings.ToLower(strings.TrimSpace(strings.TrimPrefix(line, signaturePrefix)))
	if len(provided) != 64 || strings.Trim(provided, "0123456789abcdef") != "" {
		return "", invalid
	}
	if sign.verify {
		trailerHash := sha256.Sum256([]byte(hashedBlock))
		expected := signedTrailerSignature(sign, previous, trailerHash[:])
		if !equalStreamingSignature(provided, expected) {
			return "", badSignature
		}
	}
	if _, err := r.ReadByte(); err != io.EOF {
		return "", invalid
	}
	value := ""
	found := false
	for _, rawLine := range strings.Split(trailerBlock, "\n") {
		rawLine = strings.TrimSpace(rawLine)
		if rawLine == "" {
			continue
		}
		key, rawValue, ok := strings.Cut(rawLine, ":")
		if !ok || key == "" {
			return "", invalid
		}
		key = strings.ToLower(strings.TrimSpace(key))
		if key != name || found {
			return "", invalid
		}
		rawValue = strings.TrimSpace(rawValue)
		if _, ok := decodeChecksumValue(rawValue, checksum); !ok {
			return "", invalid
		}
		value = rawValue
		found = true
	}
	if !found {
		return "", invalid
	}
	decoded, _ := decodeChecksumValue(value, checksum)
	if !bytes.Equal(decoded, checksum.Sum(nil)) {
		return "", &uploadPayloadError{"BadDigest", "The checksum did not match the decoded upload"}
	}
	return value, nil
}

func trailerChecksum(name string) hash.Hash {
	switch name {
	case "x-amz-checksum-crc32":
		return crc32.NewIEEE()
	case "x-amz-checksum-crc32c":
		return crc32.New(crc32.MakeTable(crc32.Castagnoli))
	case "x-amz-checksum-crc64nvme":
		return crc64.New(nvmeTable)
	case "x-amz-checksum-sha1":
		return sha1.New()
	case "x-amz-checksum-sha256":
		return sha256.New()
	default:
		return nil
	}
}

func readUploadLine(r *bufio.Reader) (string, bool) {
	line, err := r.ReadSlice('\n')
	if err != nil || len(line) < 2 || line[len(line)-2] != '\r' {
		return "", false
	}
	return string(line[:len(line)-2]), true
}

func decodeUploadStream(ctx context.Context, body io.Reader, dst io.Writer, length int64, name string, checksum hash.Hash) (string, *uploadPayloadError) {
	invalid := &uploadPayloadError{"InvalidRequest", "Invalid aws-chunked payload or trailer"}
	lengthMismatch := &uploadPayloadError{"InvalidRequest", "Decoded payload does not match x-amz-decoded-content-length"}
	r := bufio.NewReaderSize(body, 256)
	buffer := make([]byte, 32<<10)
	remaining := uint64(length)
	for {
		if ctx.Err() != nil {
			return "", invalid
		}
		line, ok := readUploadLine(r)
		if !ok || len(line) == 0 || len(line) > 16 || strings.Trim(line, "0123456789abcdefABCDEF") != "" {
			return "", invalid
		}
		size, err := strconv.ParseUint(line, 16, 64)
		if err != nil {
			return "", invalid
		}
		if size > remaining {
			return "", lengthMismatch
		}
		if size == 0 {
			break
		}
		remaining -= size
		for size > 0 {
			if ctx.Err() != nil {
				return "", invalid
			}
			n := min(size, uint64(len(buffer)))
			chunk := buffer[:n]
			if _, err := io.ReadFull(r, chunk); err != nil {
				return "", invalid
			}
			if written, err := dst.Write(chunk); err != nil || written != len(chunk) {
				return "", &uploadPayloadError{"InternalError", "Failed to write upload spool"}
			}
			checksum.Write(chunk)
			size -= n
		}
		if line, ok := readUploadLine(r); !ok || line != "" {
			return "", invalid
		}
	}
	if remaining != 0 {
		return "", lengthMismatch
	}
	trailer, ok := readUploadLine(r)
	key, value, found := strings.Cut(trailer, ":")
	if !ok || !found || !strings.EqualFold(name, key) {
		return "", invalid
	}
	value = strings.Trim(value, " \t")
	decoded, valid := decodeChecksumValue(value, checksum)
	if !valid {
		return "", invalid
	}
	if end, ok := readUploadLine(r); !ok || end != "" {
		return "", invalid
	}
	if _, err := r.ReadByte(); err != io.EOF {
		return "", invalid
	}
	if !bytes.Equal(decoded, checksum.Sum(nil)) {
		return "", &uploadPayloadError{"BadDigest", "The checksum did not match the decoded upload"}
	}
	return value, nil
}

func (p uploadPayload) backendRequest(ctx context.Context, method, url string, incoming http.Header, signed http.Header) (*http.Request, error) {
	body := p.body
	if p.length == 0 {
		body = http.NoBody
	}
	req, err := http.NewRequestWithContext(ctx, method, url, body)
	if err != nil {
		return nil, err
	}
	req.ContentLength = p.length
	if contentType := incoming.Get("Content-Type"); contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if p.contentEncoding != "" {
		req.Header.Set("Content-Encoding", p.contentEncoding)
	}
	applyPresignedHeaders(req, signed)
	return req, nil
}

func applyPresignedHeaders(req *http.Request, signed http.Header) {
	for key, values := range signed {
		if strings.EqualFold(key, "Host") {
			if len(values) > 0 {
				req.Host = values[0]
			}
			continue
		}
		req.Header[http.CanonicalHeaderKey(key)] = append([]string(nil), values...)
	}
}

func transferMetadata(headers http.Header) map[string]string {
	metadata := make(map[string]string)
	for key, values := range headers {
		if name, ok := strings.CutPrefix(strings.ToLower(key), "x-amz-meta-"); ok && name != "" && len(values) != 0 {
			metadata[name] = strings.Join(values, ",")
		}
	}
	return metadata
}

var getTransferHeaders = []string{"Range", "If-Match", "If-None-Match", "If-Modified-Since", "If-Unmodified-Since", "If-Range"}

// These are end-to-end response headers; never forward transport headers or
// synthesize a whole-object Content-Length for partial/error responses.
func copyTransferResponseHeaders(dst, src http.Header) {
	for key, values := range src {
		lower := strings.ToLower(key)
		if strings.HasPrefix(lower, "x-amz-meta-") {
			// SDKs can use the wire suffix as the metadata map key.
			dst[lower] = append([]string(nil), values...)
			continue
		}
		switch lower {
		case "accept-ranges", "cache-control", "content-disposition", "content-encoding", "content-language", "content-length", "content-range", "content-type", "etag", "expires", "last-modified":
		default:
			if !strings.HasPrefix(lower, "x-amz-checksum-") {
				continue
			}
		}
		dst[http.CanonicalHeaderKey(key)] = append([]string(nil), values...)
	}
}

func copyUploadResultHeaders(dst, src http.Header, payload uploadPayload) {
	for key, values := range src {
		if strings.EqualFold(key, "ETag") || strings.HasPrefix(strings.ToLower(key), "x-amz-checksum-") {
			dst[http.CanonicalHeaderKey(key)] = append([]string(nil), values...)
		}
	}
	if payload.checksumName != "" && dst.Get(payload.checksumName) == "" {
		dst.Set(payload.checksumName, payload.checksumValue)
	}
}
