package s3

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net"
	"net/url"
	"strings"
)

// Why a destination call failed, as far as it can be told from the error's
// type. A class is the part of a group key a banner can merge on.
const (
	ClassUnreachable = "unreachable"
	ClassTLS         = "tls"
	ClassAuth        = "auth"
	ClassBucket      = "bucket"
	ClassApproval    = "approval" // a private address no admin approved yet
)

// Host is the endpoint's host (and port), no scheme, path or userinfo.
func Host(endpoint string) string {
	if !strings.Contains(endpoint, "://") {
		endpoint = "//" + endpoint
	}
	if u, err := url.Parse(endpoint); err == nil && u.Host != "" {
		return u.Host
	}
	return endpoint
}

// Classify reads the cause of a failed Bucket call off the error's types,
// never its wording. class "" means no known cause: the caller keeps the
// message as it is. Only call it for an error the destination itself
// returned, so a Docker or dump failure is never read as "cannot reach".
func Classify(err error, endpoint, bucket string) (class, text string) {
	host := Host(endpoint)
	var (
		cert  x509.CertificateInvalidError
		auth  x509.UnknownAuthorityError
		hname x509.HostnameError
		verr  *tls.CertificateVerificationError
		api   interface{ ErrorCode() string }
		http  interface{ HTTPStatusCode() int }
		nerr  net.Error
	)
	switch {
	case errors.Is(err, errNotPublic): // the dialer's refusal arrives inside a net.OpError
		return ClassApproval, host + " waits for admin approval"
	case errors.Is(err, context.Canceled): // a net.Error by type, but no host failed
		return "", ""
	case errors.As(err, &cert), errors.As(err, &auth), errors.As(err, &hname), errors.As(err, &verr):
		return ClassTLS, host + " has a bad certificate"
	case errors.As(err, &api):
		switch code := api.ErrorCode(); code {
		case "AccessDenied", "InvalidAccessKeyId", "SignatureDoesNotMatch":
			return ClassAuth, host + " refused the credentials"
		case "NoSuchBucket":
			return ClassBucket, "bucket " + bucket + " is missing on " + host
		case "":
		default:
			if errors.As(err, &http) && (http.HTTPStatusCode() == 401 || http.HTTPStatusCode() == 403) {
				return ClassAuth, host + " refused the credentials"
			}
			return "code:" + code, host + " answered " + code
		}
	case errors.As(err, &http) && (http.HTTPStatusCode() == 401 || http.HTTPStatusCode() == 403):
		return ClassAuth, host + " refused the credentials"
	case errors.As(err, &nerr):
		return ClassUnreachable, "cannot reach " + host
	}
	return "", ""
}
