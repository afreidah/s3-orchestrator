// -------------------------------------------------------------------------------
// Authentication - AWS Signature Version 4 Verification
//
// Author: Alex Freidah
//
// Implements AWS SigV4 signature verification for S3 client compatibility. Parses
// the Authorization header or presigned URL query parameters, reconstructs the
// canonical request, and verifies the HMAC-SHA256 signature chain. A signature is
// the only proof this accepts: one credential type reaches every surface.
//
// BucketRegistry maps client credentials to virtual buckets, enabling multi-tenant
// access with per-bucket credential isolation.
// -------------------------------------------------------------------------------

package auth

import (
	"cmp"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/afreidah/s3-orchestrator/internal/provisioning"
	"github.com/afreidah/s3-orchestrator/internal/util/syncutil"
)

// sigV4MaxSkew is the maximum allowed clock skew for SigV4 request timestamps.
const sigV4MaxSkew = 15 * time.Minute

// presignedMaxExpiry is the maximum allowed expiry for presigned URLs (7 days,
// matching the AWS S3 limit).
const presignedMaxExpiry = 7 * 24 * time.Hour

// amzHeaderPrefix marks the headers a SigV4 signature has to cover.
const amzHeaderPrefix = "x-amz-"

// The generic rejection message and the SigV4 Authorization scheme prefix.
const (
	errAuthFailed   = "authentication failed"
	sigV4Prefix     = "AWS4-HMAC-SHA256 "
	unsignedPayload = "UNSIGNED-PAYLOAD"

	// dummySecret keeps an unknown access key costing the same work as a known
	// one, so response timing cannot be used to enumerate valid keys.
	dummySecret = "dummy-secret-for-constant-time-auth"
)

// -------------------------------------------------------------------------
// BUCKET REGISTRY
// -------------------------------------------------------------------------

// ErrDuplicateCredential means two config buckets claim the same client
// credential, so no unambiguous identity exists for it.
var ErrDuplicateCredential = errors.New("credential claimed by more than one bucket")

// entry is one proof of an identity: the secret that verifies it and the user it
// authenticates as. Several entries may share one user, which is what lets a
// keypair be replaced while its siblings keep working.
type entry struct {
	secret string
	user   *User
}

// BucketRegistry resolves client credentials to the identity behind them.
type BucketRegistry struct {
	byAccessKey map[string]entry      // access_key_id -> identity and its secret
	byUserID    map[string]*User      // user id -> identity, for a caller that proved itself another way
	notices     []provisioning.Notice // what registration found and served through anyway
}

// NewBucketRegistry builds a credential-to-identity lookup from the merged view
// of config and stored provisioning.
//
// Config wins a collision: a stored credential whose access key config also
// declares is shadowed rather than rejected, so editing the config file cannot
// stop the instance from starting. Two config credentials claiming one access
// key is an error, which keeps a validation gap from becoming a cross-bucket
// grant.
func NewBucketRegistry(v *provisioning.View) (*BucketRegistry, error) {
	br := &BucketRegistry{
		byAccessKey: make(map[string]entry),
		byUserID:    make(map[string]*User, len(v.Users)),
		notices:     slices.Clone(v.Notices),
	}

	users := make(map[string]*User, len(v.Users))
	for i := range v.Users {
		u := &v.Users[i]
		users[u.ID] = &User{
			ID:         u.ID,
			Name:       u.Name,
			FromConfig: u.Source == provisioning.SourceConfig,
			grants:     maps.Clone(u.Grants),
			allBuckets: u.AllBuckets,
			admin:      maps.Clone(u.Admin),
		}
		br.byUserID[u.ID] = users[u.ID]
	}

	// Config credentials claim their keys first, so a stored one colliding with
	// a config one is the case that gets shadowed rather than the reverse.
	if err := br.register(v.Credentials, users, provisioning.SourceConfig); err != nil {
		return nil, err
	}
	if err := br.register(v.Credentials, users, provisioning.SourceStore); err != nil {
		return nil, err
	}
	return br, nil
}

// Notices reports what assembly found and served through anyway, for the caller
// that logs them at startup and after each reload.
func (br *BucketRegistry) Notices() []provisioning.Notice {
	return br.notices
}

// LiveRegistry holds the registry in force, which a reload or a provisioning
// change swaps whole. Every surface that authenticates reads it per request, so
// none of them misses a swap or depends on another surface to hold it.
type LiveRegistry struct {
	syncutil.AtomicConfig[BucketRegistry]
}

// NewLiveRegistry builds a holder serving br until the first swap.
func NewLiveRegistry(br *BucketRegistry) *LiveRegistry {
	live := &LiveRegistry{}
	live.Store(br)
	return live
}

// register adds every credential from one source, in the order that makes config
// authoritative.
func (br *BucketRegistry) register(creds []provisioning.Credential, users map[string]*User, src provisioning.Source) error {
	for i := range creds {
		c := &creds[i]
		if c.Source != src {
			continue
		}
		u, ok := users[c.UserID]
		if !ok {
			continue
		}
		if err := br.addKeypair(c, u); err != nil {
			return err
		}
	}
	return nil
}

// addKeypair registers a credential's access key, shadowing a stored one that
// collides with config and refusing a collision between two config credentials.
func (br *BucketRegistry) addKeypair(c *provisioning.Credential, u *User) error {
	if c.AccessKeyID == "" || c.Secret == "" {
		return nil
	}
	if prior, ok := br.byAccessKey[c.AccessKeyID]; ok {
		if c.Source == provisioning.SourceStore {
			br.notices = append(br.notices, provisioning.Notice{
				Kind: provisioning.NoticeCredentialShadowed,
				Detail: fmt.Sprintf("stored access key %q is shadowed by a config credential",
					c.AccessKeyID),
			})
			return nil
		}
		return fmt.Errorf("%w: access key %q claimed by %q and %q",
			ErrDuplicateCredential, c.AccessKeyID, prior.user.Name, u.Name)
	}
	br.byAccessKey[c.AccessKeyID] = entry{secret: c.Secret, user: u}
	return nil
}

// UserByID returns the identity with the given id. It authenticates nothing;
// the caller must already have proved who it is.
func (br *BucketRegistry) UserByID(id string) (*User, bool) {
	u, ok := br.byUserID[id]
	return u, ok
}

// UserByAccessKey returns the identity an access key belongs to now, without
// checking the secret. Dashboard sessions call it per request so revocation applies.
func (br *BucketRegistry) UserByAccessKey(accessKey string) (*User, bool) {
	e, ok := br.byAccessKey[accessKey]
	if !ok {
		return nil, false
	}
	return e.user, true
}

// AuthenticateSecret verifies a keypair submitted by a form login.
func (br *BucketRegistry) AuthenticateSecret(accessKey, secret string) (*User, error) {
	return br.verify(accessKey, func(known string) error {
		if subtle.ConstantTimeCompare([]byte(secret), []byte(known)) != 1 {
			return errors.New(errAuthFailed)
		}
		return nil
	})
}

// verify runs check against the secret accessKey proves itself with and
// returns the identity behind it. An unknown key is checked against
// dummySecret, so the time a check takes cannot reveal which keys exist.
func (br *BucketRegistry) verify(accessKey string, check func(secret string) error) (*User, error) {
	e, ok := br.byAccessKey[accessKey]
	if !ok {
		e.secret = dummySecret
	}
	if err := check(e.secret); err != nil || !ok {
		return nil, errors.New(errAuthFailed)
	}
	return e.user, nil
}

// Authenticate verifies the request and returns the identity behind the
// credential that proved it, plus, when the SigV4 seed signature declares a
// streaming payload, the StreamingMaterial the transport layer needs to verify
// and decode the chunk chain. The streaming return is nil for non-streaming
// requests and presigned URLs. Bucket authorization is left to the returned
// User.
func (br *BucketRegistry) Authenticate(r *http.Request) (*User, *StreamingMaterial, error) {
	var c sigV4Claim
	switch authHeader := r.Header.Get("Authorization"); {
	case strings.HasPrefix(authHeader, sigV4Prefix):
		c = headerClaim(r, authHeader)
	case isPresignedRequest(r):
		c = presignedClaim(r)
	default:
		return nil, nil, fmt.Errorf("missing authentication credentials")
	}
	var mat *StreamingMaterial
	u, err := br.verify(c.accessKey(), func(secret string) (err error) {
		mat, err = c.verify(r, secret)
		return err
	})
	if err != nil {
		return nil, nil, err
	}
	return u, mat, nil
}

// -------------------------------------------------------------------------
// SIGV4 VERIFICATION
// -------------------------------------------------------------------------

// Note on signing-key derivation timing.
//
// SigV4 verification derives a per-request signing key via four chained
// HMAC-SHA256 operations (date, region, service, "aws4_request"). The
// straightforward optimization is to memoize the result per access-key
// for the duration of a date+region+service window  -  the inputs only
// change when the dateStamp rolls over (once per day)  -  but that creates
// a request-latency side channel: cache hits skip the HMACs while
// cache-miss / unknown-key paths run them every time. An attacker who
// times responses can then distinguish "is this access key registered?"
// without ever producing a valid signature.
//
// We therefore derive on every request, paying ~4 HMAC-SHA256 ops
// (~few microseconds, dwarfed by network latency) to keep both paths
// timing-equivalent. A signing-key cache needs a constant-time strategy
// that doesn't leak known-vs-unknown before it can be added.

// sigV4Claim is what a request presents as its SigV4 signature, from either
// the Authorization header or a presigned URL's query string.
type sigV4Claim struct {
	credential    string
	signedHeaders string
	signature     string
	amzDate       string
	presigned     bool
	expires       string
}

// headerClaim reads the claim of a request signed in its Authorization header.
func headerClaim(r *http.Request, authHeader string) sigV4Claim {
	credential, signedHeaders, signature := parseSigV4FieldsDirect(authHeader[len(sigV4Prefix):])
	return sigV4Claim{
		credential:    credential,
		signedHeaders: signedHeaders,
		signature:     signature,
		amzDate:       r.Header.Get("X-Amz-Date"),
	}
}

// presignedClaim reads the claim of a presigned URL from its query string.
func presignedClaim(r *http.Request) sigV4Claim {
	q := r.URL.Query()
	return sigV4Claim{
		credential:    q.Get("X-Amz-Credential"),
		signedHeaders: q.Get("X-Amz-SignedHeaders"),
		signature:     q.Get("X-Amz-Signature"),
		amzDate:       q.Get("X-Amz-Date"),
		presigned:     true,
		expires:       q.Get("X-Amz-Expires"),
	}
}

// accessKey returns the access key the claim's credential names.
func (c *sigV4Claim) accessKey() string {
	key, _, _ := strings.Cut(c.credential, "/")
	return key
}

// verify checks the claim against secret. For a header-signed request that
// declares a streaming payload, it also returns the StreamingMaterial the
// transport layer verifies the chunk chain with.
func (c *sigV4Claim) verify(r *http.Request, secret string) (*StreamingMaterial, error) {
	scope, signedHeaders, err := parseSigV4Credential(c.credential, c.signedHeaders)
	if err != nil {
		return nil, err
	}
	reqTime, err := parseSigV4Time(c.amzDate, scope.date)
	if err != nil {
		return nil, err
	}
	if err := c.fresh(reqTime); err != nil {
		return nil, err
	}
	signingKey, err := verifySigV4Signature(c.canonicalRequest(r, signedHeaders), c.signature, secret, scope, c.amzDate)
	if err == nil {
		err = requireSignedAmzHeaders(r.Header, signedHeaders)
	}
	if err != nil || c.presigned {
		return nil, err
	}
	return streamingMaterialFromRequest(r, c.signature, signingKey, scope.String(), c.amzDate)
}

// requireSignedAmzHeaders refuses a request carrying an x-amz- header its
// signature does not cover, as AWS does: a header outside the signature could
// change what the signed request does.
func requireSignedAmzHeaders(h http.Header, signedHeaders []string) error {
	for name := range h {
		if len(name) < len(amzHeaderPrefix) || !strings.EqualFold(name[:len(amzHeaderPrefix)], amzHeaderPrefix) {
			continue
		}
		if !slices.ContainsFunc(signedHeaders, func(s string) bool { return strings.EqualFold(s, name) }) {
			return fmt.Errorf("header %s is not signed", name)
		}
	}
	return nil
}

// fresh rejects a replayed claim: a header signature outside the clock-skew
// window, or a presigned URL past its X-Amz-Expires.
func (c *sigV4Claim) fresh(reqTime time.Time) error {
	if c.presigned {
		return validatePresignedExpiry(reqTime, c.expires)
	}
	if skew := time.Since(reqTime).Abs(); skew > sigV4MaxSkew {
		return fmt.Errorf("request timestamp too skewed (%s)", skew.Truncate(time.Second))
	}
	return nil
}

// canonicalRequest builds the canonical request the claim was signed over. A
// presigned URL leaves X-Amz-Signature out of the query and is always signed
// over an unsigned payload.
func (c *sigV4Claim) canonicalRequest(r *http.Request, signedHeaders []string) string {
	q := r.URL.Query()
	payloadHash := cmp.Or(r.Header.Get("X-Amz-Content-Sha256"), unsignedPayload)
	if c.presigned {
		q.Del("X-Amz-Signature")
		payloadHash = unsignedPayload
	}
	return buildCanonicalRequest(r, signedHeaders, q, payloadHash)
}

// credentialScope is the date, region and service a signature is bound to.
type credentialScope struct {
	date, region, service string
}

// String renders the scope as it appears in the string to sign.
func (s credentialScope) String() string {
	return s.date + "/" + s.region + "/" + s.service + "/aws4_request"
}

// parseSigV4Credential splits the SigV4 credential scope and validates the
// signed-headers list contains "host" (which the spec requires to defeat
// cross-endpoint replay). Returns the scope plus the expanded header list.
func parseSigV4Credential(credential, signedHeadersStr string) (credentialScope, []string, error) {
	credParts := strings.SplitN(credential, "/", 5)
	if len(credParts) != 5 {
		return credentialScope{}, nil, fmt.Errorf("malformed credential scope")
	}
	signedHeaders := strings.Split(signedHeadersStr, ";")
	if !slices.Contains(signedHeaders, "host") {
		return credentialScope{}, nil, fmt.Errorf("host header must be signed")
	}
	return credentialScope{date: credParts[1], region: credParts[2], service: credParts[3]}, signedHeaders, nil
}

// parseSigV4Time parses the SigV4 amzDate (yyyymmddTHHMMSSZ) and asserts
// that its date prefix matches the credential scope's dateStamp  -  this
// prevents replaying a signing key derived for a different day.
func parseSigV4Time(amzDate, dateStamp string) (time.Time, error) {
	reqTime, err := time.Parse("20060102T150405Z", amzDate)
	if err != nil {
		return time.Time{}, fmt.Errorf("malformed X-Amz-Date: %w", err)
	}
	if amzDate[:8] != dateStamp {
		return time.Time{}, fmt.Errorf("credential date does not match X-Amz-Date")
	}
	return reqTime, nil
}

// verifySigV4Signature computes the SigV4 stringToSign + signing key and
// compares the resulting signature to the request's signature in
// constant time. Returns the derived signing key on success so the
// caller can chain it into per-chunk validation for streaming requests.
// Shared by the header and presigned verification paths.
func verifySigV4Signature(canonicalRequest, signature, secret string, scope credentialScope, amzDate string) ([]byte, error) {
	stringToSign := "AWS4-HMAC-SHA256\n" + amzDate + "\n" + scope.String() + "\n" + hashSHA256([]byte(canonicalRequest))
	signingKey := deriveSigningKey(secret, scope.date, scope.region, scope.service)
	expectedSig := hex.EncodeToString(hmacSHA256(signingKey, stringToSign))
	if !hmac.Equal([]byte(expectedSig), []byte(signature)) {
		return nil, fmt.Errorf("signature mismatch")
	}
	return signingKey, nil
}

// -------------------------------------------------------------------------
// PRESIGNED URL VERIFICATION
// -------------------------------------------------------------------------

// isPresignedRequest returns true if the request carries SigV4 credentials
// in query string parameters (presigned URL).
func isPresignedRequest(r *http.Request) bool {
	return r.URL.Query().Get("X-Amz-Algorithm") != ""
}

// validatePresignedExpiry rejects presigned URLs whose X-Amz-Expires value
// is malformed, exceeds the seven-day cap, or has elapsed relative to the
// presigning timestamp.
func validatePresignedExpiry(reqTime time.Time, expiresStr string) error {
	expirySecs, err := strconv.ParseInt(expiresStr, 10, 64)
	if err != nil || expirySecs <= 0 {
		return fmt.Errorf("invalid X-Amz-Expires value")
	}
	// Validate against the 7-day maximum before converting to time.Duration
	// to prevent integer overflow on large values.
	if expirySecs > int64(presignedMaxExpiry.Seconds()) {
		return fmt.Errorf("X-Amz-Expires exceeds maximum (%s)", presignedMaxExpiry)
	}
	if time.Now().After(reqTime.Add(time.Duration(expirySecs) * time.Second)) {
		return fmt.Errorf("presigned URL has expired")
	}
	return nil
}

// writeCanonicalHeadersAndSigned emits the four lines of the SigV4
// canonical request that fall between the canonical query string and
// the payload hash: each `name:value` header pair, a blank line, the
// semicolon-joined SignedHeaders list, and the closing newline.
// signedHeaders is lowercased in place so callers see the same form
// the SigV4 string-to-sign expects.
func writeCanonicalHeadersAndSigned(b *strings.Builder, r *http.Request, signedHeaders []string) {
	for i, h := range signedHeaders {
		h = strings.ToLower(stripWhitespace(h))
		signedHeaders[i] = h
		val := strings.TrimSpace(r.Header.Get(h))
		if h == "host" && val == "" {
			val = r.Host
		}
		val = collapseWhitespace(val)
		b.WriteString(h)
		b.WriteByte(':')
		b.WriteString(val)
		b.WriteByte('\n')
	}
	b.WriteByte('\n')

	for i, h := range signedHeaders {
		if i > 0 {
			b.WriteByte(';')
		}
		b.WriteString(h)
	}
	b.WriteByte('\n')
}

// -------------------------------------------------------------------------
// HELPERS
// -------------------------------------------------------------------------

// parseSigV4FieldsDirect extracts Credential, SignedHeaders, and Signature
// from the SigV4 auth header without allocating a map.
func parseSigV4FieldsDirect(s string) (credential, signedHeaders, signature string) {
	for s != "" {
		part := s
		if i := strings.IndexByte(s, ','); i >= 0 {
			part = s[:i]
			s = s[i+1:]
		} else {
			s = ""
		}
		part = strings.TrimSpace(part)
		if i := strings.IndexByte(part, '='); i > 0 {
			switch part[:i] {
			case "Credential":
				credential = part[i+1:]
			case "SignedHeaders":
				signedHeaders = part[i+1:]
			case "Signature":
				signature = part[i+1:]
			}
		}
	}
	return
}

// buildCanonicalRequest constructs the canonical request string per SigV4
// spec, over the given query and payload hash.
func buildCanonicalRequest(r *http.Request, signedHeaders []string, query url.Values, payloadHash string) string {
	var b strings.Builder
	b.Grow(512) // fits a typical request, presigned query included

	// Method
	b.WriteString(r.Method)
	b.WriteByte('\n')

	// Canonical URI - the wire-form path (RawPath when set, Path
	// otherwise) preserves %XX sequences byte-for-byte so the canonical
	// request matches what AWS SDKs sign for the same URL.
	encodePath(&b, canonicalPath(r))
	b.WriteByte('\n')

	buildCanonicalQueryString(&b, query)
	b.WriteByte('\n')

	writeCanonicalHeadersAndSigned(&b, r, signedHeaders)
	b.WriteString(payloadHash)
	return b.String()
}

// buildCanonicalQueryString writes sorted, URI-encoded query parameters per
// the SigV4 spec (RFC 3986 encoding where spaces become %20, not +).
func buildCanonicalQueryString(b *strings.Builder, values url.Values) {
	if len(values) == 0 {
		return
	}

	params := make([]string, 0, len(values))
	for k, vs := range values {
		for _, v := range vs {
			params = append(params, sigV4Encode(k)+"="+sigV4Encode(v))
		}
	}
	slices.Sort(params)
	for i, p := range params {
		if i > 0 {
			b.WriteByte('&')
		}
		b.WriteString(p)
	}
}

// sigV4Encode performs URI encoding per the SigV4 spec: RFC 3986 unreserved
// characters (A-Z, a-z, 0-9, '-', '.', '_', '~') are not encoded, everything
// else is percent-encoded. Unlike url.QueryEscape, spaces become %20 not +.
func sigV4Encode(s string) string {
	return strings.ReplaceAll(url.QueryEscape(s), "+", "%20")
}

// canonicalPath returns the path as the client sent it, keeping encodings like
// %2F, for SigV4 canonicalisation.
func canonicalPath(r *http.Request) string {
	if r.URL.RawPath != "" {
		return r.URL.RawPath
	}
	return r.URL.Path
}

// encodePath emits the canonical URI for SigV4. The input is already in
// the wire-encoded form (see canonicalPath), so this function preserves
// %XX sequences verbatim and only encodes raw bytes that the wire form
// did not already encode. Slashes stay as literal separators per the
// SigV4 S3 contract (do-not-double-encode mode used by all AWS SDKs).
func encodePath(b *strings.Builder, wirePath string) {
	if wirePath == "" {
		b.WriteByte('/')
		return
	}
	// Index-controlled rather than range: the already-encoded-triplet case
	// advances i past the two hex digits it consumed, which range-over-int
	// would ignore.
	for i := 0; i < len(wirePath); i++ {
		c := wirePath[i]
		switch {
		case c == '/':
			b.WriteByte('/')
		case c == '%' && i+2 < len(wirePath) && isHexByte(wirePath[i+1]) && isHexByte(wirePath[i+2]):
			// Already-encoded triplet  -  pass the % and its two hex
			// digits through verbatim so the byte-for-byte canonical
			// URI matches the SDK's signed form.
			b.WriteByte('%')
			b.WriteByte(wirePath[i+1])
			b.WriteByte(wirePath[i+2])
			i += 2
		case isUnreservedPathByte(c):
			b.WriteByte(c)
		default:
			b.WriteByte('%')
			b.WriteByte(hexUpper[c>>4])
			b.WriteByte(hexUpper[c&0x0F])
		}
	}
}

// hexUpper is the uppercase hex alphabet used for percent-encoding output.
const hexUpper = "0123456789ABCDEF"

// isHexByte reports whether b is an ASCII hex digit.
func isHexByte(b byte) bool {
	return (b >= '0' && b <= '9') || (b >= 'a' && b <= 'f') || (b >= 'A' && b <= 'F')
}

// isUnreservedPathByte reports whether b is in the SigV4 path unreserved
// set (RFC 3986 unreserved: A-Z a-z 0-9 - . _ ~). Every other byte is
// percent-encoded when it appears in raw form in the wire path.
func isUnreservedPathByte(b byte) bool {
	switch {
	case b >= 'A' && b <= 'Z':
		return true
	case b >= 'a' && b <= 'z':
		return true
	case b >= '0' && b <= '9':
		return true
	case b == '-' || b == '.' || b == '_' || b == '~':
		return true
	}
	return false
}

// deriveSigningKey computes the SigV4 signing key from the secret. The four
// steps share one digest and pad, so a request pays for one SHA-256 state
// rather than two per step. A known and an unknown access key do the same work.
func deriveSigningKey(secret, dateStamp, region, service string) []byte {
	m := &hmacSHA256State{d: sha256.New()}
	var key [sha256.Size]byte
	m.sum(&key, []byte("AWS4"+secret), dateStamp)
	m.sum(&key, key[:], region)
	m.sum(&key, key[:], service)
	m.sum(&key, key[:], "aws4_request")
	return key[:]
}

// hmacSHA256 computes HMAC-SHA256.
func hmacSHA256(key []byte, msg string) []byte {
	var out [sha256.Size]byte
	(&hmacSHA256State{d: sha256.New()}).sum(&out, key, msg)
	return out[:]
}

// hmacSHA256State is a reusable SHA-256 digest and pad for computing HMACs in
// sequence. crypto/hmac fixes its key at construction, which a key chain
// cannot reuse.
type hmacSHA256State struct {
	d   hash.Hash
	pad [sha256.BlockSize]byte
}

// sum writes HMAC-SHA256(key, msg) into out, following RFC 2104. key may
// alias out.
func (m *hmacSHA256State) sum(out *[sha256.Size]byte, key []byte, msg string) {
	if len(key) > sha256.BlockSize {
		hashed := sha256.Sum256(key)
		key = hashed[:]
	}
	clear(m.pad[:])
	copy(m.pad[:], key)
	for i := range m.pad {
		m.pad[i] ^= 0x36
	}
	m.d.Reset()
	m.d.Write(m.pad[:])
	_, _ = io.WriteString(m.d, msg)
	m.d.Sum(out[:0])
	for i := range m.pad {
		m.pad[i] ^= 0x36 ^ 0x5c
	}
	m.d.Reset()
	m.d.Write(m.pad[:])
	m.d.Write(out[:])
	m.d.Sum(out[:0])
}

// hashSHA256 computes a hex-encoded SHA256 hash.
func hashSHA256(data []byte) string {
	h := sha256.Sum256(data)
	return hex.EncodeToString(h[:])
}

// collapseWhitespace replaces runs of whitespace (spaces, tabs, newlines)
// with a single space, per the SigV4 canonical header value rules. A value
// that needs no rewrite is returned as is. Works on bytes so the value's other
// bytes reach the canonical request exactly as the client signed them.
func collapseWhitespace(s string) string {
	if !strings.ContainsAny(s, "\t\n\r") && !strings.Contains(s, "  ") {
		return s
	}
	b := make([]byte, 0, len(s))
	for i := range len(s) {
		switch c := s[i]; c {
		case ' ', '\t', '\n', '\r':
			if len(b) == 0 || b[len(b)-1] != ' ' {
				b = append(b, ' ')
			}
		default:
			b = append(b, c)
		}
	}
	return string(b)
}

// stripWhitespace removes all whitespace characters from a string. Used for
// header names which must not contain any whitespace per HTTP spec.
// strings.Map returns a name with none unchanged, without allocating.
func stripWhitespace(s string) string {
	return strings.Map(func(r rune) rune {
		if r == ' ' || r == '\t' || r == '\n' || r == '\r' {
			return -1
		}
		return r
	}, s)
}
