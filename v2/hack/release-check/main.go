// release-check tells the release workflows whether to release a version: it prints
//
//	version=VERSION
//	release=true    if REPOSITORY:VERSION does not exist on the registry yet
//	release=false   if it does
//
// for $GITHUB_OUTPUT, e.g.
//
//	go run ./hack/release-check ghcr.io/cybozu-go/coil "$(cat ../TAG)" >> "$GITHUB_OUTPUT"
//
// It reads the registry anonymously. Any answer other than "exists" or "does not exist" is an error, so
// that a published version is never released again because it could not be checked.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"
)

var versionRe = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+$`)

func main() {
	if len(os.Args) != 3 {
		fmt.Fprintln(os.Stderr, "usage: release-check REPOSITORY VERSION")
		os.Exit(2)
	}
	repository, version := os.Args[1], os.Args[2]
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	release, err := shouldRelease(ctx, repository, version)
	if err != nil {
		fmt.Fprintf(os.Stderr, "::error::%v\n", err)
		os.Exit(1)
	}
	fmt.Printf("version=%s\nrelease=%t\n", version, release)
}

func shouldRelease(ctx context.Context, repository, version string) (bool, error) {
	if !versionRe.MatchString(version) {
		return false, fmt.Errorf("the version must be X.Y.Z, got %q", version)
	}
	host, name, ok := strings.Cut(repository, "/")
	if !ok {
		return false, fmt.Errorf("%q is not HOST/NAME", repository)
	}
	token, err := getToken(ctx, host, name)
	if errors.Is(err, errNoRepository) {
		return true, nil // the first release creates the repository
	}
	if err != nil {
		return false, err
	}
	exists, err := tagExists(ctx, host, name, version, token)
	if err != nil {
		return false, err
	}
	return !exists, nil
}

// errNoRepository: ghcr.io denies an anonymous token for a repository that does not exist (403 DENIED).
// A private repository gives 401 instead, which is an error.
var errNoRepository = errors.New("the repository does not exist")

// getToken gets an anonymous pull token for the repository.
func getToken(ctx context.Context, host, name string) (string, error) {
	u := fmt.Sprintf("https://%s/token?scope=%s", host, url.QueryEscape("repository:"+name+":pull"))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return "", err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	var body struct {
		Token  string `json:"token"`
		Errors []struct {
			Code string `json:"code"`
		} `json:"errors"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&body); err != nil {
		return "", fmt.Errorf("token for %s/%s: %s: %w", host, name, resp.Status, err)
	}
	switch {
	case resp.StatusCode == http.StatusOK && body.Token != "":
		return body.Token, nil
	case resp.StatusCode == http.StatusForbidden && len(body.Errors) > 0 && body.Errors[0].Code == "DENIED":
		return "", errNoRepository
	default:
		return "", fmt.Errorf("token for %s/%s: %s", host, name, resp.Status)
	}
}

// tagExists tells whether the tag exists in the repository.
func tagExists(ctx context.Context, host, name, tag, token string) (bool, error) {
	u := fmt.Sprintf("https://%s/v2/%s/manifests/%s", host, name, tag)
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, u, nil)
	if err != nil {
		return false, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", strings.Join([]string{
		"application/vnd.oci.image.index.v1+json",
		"application/vnd.docker.distribution.manifest.list.v2+json",
		"application/vnd.oci.image.manifest.v1+json",
		"application/vnd.docker.distribution.manifest.v2+json",
	}, ", "))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return false, err
	}
	resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
		return true, nil
	case http.StatusNotFound:
		return false, nil
	default:
		return false, fmt.Errorf("%s/%s:%s: %s", host, name, tag, resp.Status)
	}
}
