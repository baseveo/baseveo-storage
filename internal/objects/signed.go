package objects

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/url"
	"strings"
	"time"
)

const (
	maximumSignedURLLifetime = 7 * 24 * time.Hour
	uploadTokenLifetime      = 2 * time.Hour
	maximumBatchNames        = 1000
)

// SignedURL is a link to one file, or why it could not be signed.
type SignedURL struct {
	Name string `json:"name"`
	// URL is relative to the storage API root, /storage/v1 behind the gateway.
	URL   string `json:"signed_url,omitempty"`
	Error string `json:"error,omitempty"`
}

// SignedUpload is a link that uploads one file, and the token it carries.
type SignedUpload struct {
	// URL is relative to the storage API root, /storage/v1 behind the gateway.
	URL   string `json:"signed_url"`
	Token string `json:"token"`
}

// SignURL returns a link that serves the current contents of a file the caller can read, to
// anyone, for expiresIn.
func (service *Service) SignURL(ctx context.Context, caller Caller, location Location, expiresIn time.Duration) (string, error) {
	if err := checkLifetime(expiresIn); err != nil {
		return "", err
	}
	if err := checkLocation(location); err != nil {
		return "", err
	}
	object, err := service.metadata.GetObject(ctx, caller, location.Bucket, location.Name)
	if err != nil {
		return "", err
	}
	return service.signedURL(object, expiresIn), nil
}

// SignURLs signs several files of one bucket. A file the caller cannot read gets an error in
// its entry instead of failing the others.
func (service *Service) SignURLs(ctx context.Context, caller Caller, bucket string, names []string, expiresIn time.Duration) ([]SignedURL, error) {
	if err := checkLifetime(expiresIn); err != nil {
		return nil, err
	}
	if err := CheckBucketID(bucket); err != nil {
		return nil, err
	}
	if err := checkBatch(names); err != nil {
		return nil, err
	}
	signed := make([]SignedURL, 0, len(names))
	for _, name := range names {
		if CheckObjectName(name) != nil {
			signed = append(signed, SignedURL{Name: name, Error: ReasonInvalidObjectName})
			continue
		}
		object, err := service.metadata.GetObject(ctx, caller, bucket, name)
		if errors.Is(err, ErrNotFound) {
			signed = append(signed, SignedURL{Name: name, Error: "not_found"})
			continue
		}
		if err != nil {
			return nil, err
		}
		signed = append(signed, SignedURL{Name: name, URL: service.signedURL(object, expiresIn)})
	}
	return signed, nil
}

// DownloadSigned opens the file a signed link points to. The contents must still be the ones
// signed: a replaced or deleted file is not found.
func (service *Service) DownloadSigned(ctx context.Context, location Location, token string) (Object, io.ReadSeekCloser, error) {
	if err := checkLocation(location); err != nil {
		return Object{}, nil, err
	}
	fileID, err := service.signer.verify(token, location, service.now())
	if err != nil {
		return Object{}, nil, err
	}
	object, err := service.metadata.GetSignedObject(ctx, location, fileID)
	if err != nil {
		return Object{}, nil, err
	}
	return service.open(ctx, object)
}

// SignUpload returns a link that uploads one file at location, once, within two hours, with the
// caller's identity: policies decide when the file arrives.
func (service *Service) SignUpload(ctx context.Context, caller Caller, location Location, upsert bool) (SignedUpload, error) {
	if err := checkLocation(location); err != nil {
		return SignedUpload{}, err
	}
	if _, err := service.metadata.BucketLimits(ctx, location.Bucket); err != nil {
		return SignedUpload{}, err
	}
	token := service.newSecret()
	now := service.now()
	err := service.metadata.SaveUploadToken(ctx, UploadToken{
		Hash: hashToken(token), Location: location, Upsert: upsert, Caller: caller,
		ExpiresAt: now.Add(uploadTokenLifetime),
	}, now)
	if err != nil {
		return SignedUpload{}, err
	}
	return SignedUpload{URL: "/upload/sign/" + escapeLocation(location) + "?token=" + url.QueryEscape(token), Token: token}, nil
}

// UploadSigned stores a file with an upload token, as the caller who asked for the token. The
// token is used up even when the upload is then refused.
func (service *Service) UploadSigned(ctx context.Context, token string, request UploadRequest) (Object, bool, error) {
	if err := checkLocation(request.Location); err != nil {
		return Object{}, false, err
	}
	if token == "" {
		return Object{}, false, ErrInvalidSignature
	}
	saved, err := service.metadata.UseUploadToken(ctx, hashToken(token), service.now())
	if err != nil {
		return Object{}, false, err
	}
	if saved.Location != request.Location {
		return Object{}, false, ErrInvalidSignature
	}
	request.Replace = saved.Upsert
	return service.Upload(ctx, saved.Caller, request)
}

func (service *Service) signedURL(object Object, expiresIn time.Duration) string {
	location := Location{Bucket: object.Bucket, Name: object.Name}
	token := service.signer.sign(location, object.FileID, service.now().Add(expiresIn))
	return "/sign/" + escapeLocation(location) + "?token=" + url.QueryEscape(token)
}

func checkLifetime(expiresIn time.Duration) error {
	if expiresIn < time.Second || expiresIn > maximumSignedURLLifetime {
		return &InputError{
			Reason: ReasonOutOfRange, Parameter: "expires_in",
			Message: fmt.Sprintf("expires_in must be between 1 and %d seconds", int64(maximumSignedURLLifetime/time.Second)),
		}
	}
	return nil
}

func checkBatch(names []string) error {
	if len(names) == 0 || len(names) > maximumBatchNames {
		return &InputError{Reason: ReasonOutOfRange, Parameter: "names", Message: fmt.Sprintf("names must hold 1 to %d names", maximumBatchNames)}
	}
	return nil
}

// escapeLocation writes bucket/name for a URL path, escaping each segment of the name.
func escapeLocation(location Location) string {
	segments := strings.Split(location.Name, "/")
	for index, segment := range segments {
		segments[index] = url.PathEscape(segment)
	}
	return location.Bucket + "/" + strings.Join(segments, "/")
}

func hashToken(token string) []byte {
	sum := sha256.Sum256([]byte(token))
	return sum[:]
}
