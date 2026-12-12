package secrets

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
)

// Store writes value under a reference's key in OpenBao, keeping the
// secret's other keys. A value that is a JSON object is kept as one, as an
// operator would write a structured credential. The write is
// check-and-set against the version read, so two writers cannot lose each
// other's keys. The value is never logged or put in an error.
func (o *OpenBao) Store(ctx context.Context, ref, value string) error {
	path, key, err := parseRef(ref)
	if err != nil {
		return err
	}
	target := "/v1/" + o.cfg.Mount + "/data/" + path
	var cur struct {
		Data struct {
			Data     map[string]any `json:"data"`
			Metadata struct {
				Version int `json:"version"`
			} `json:"metadata"`
		} `json:"data"`
	}
	data := map[string]any{}
	options := map[string]any{"cas": 0} // a new secret: written only if none appeared meanwhile
	err = o.call(ctx, http.MethodGet, target, nil, &cur, true)
	var api *APIError
	switch {
	case err == nil:
		for k, v := range cur.Data.Data {
			data[k] = v
		}
		options["cas"] = cur.Data.Metadata.Version
	case errors.As(err, &api) && api.Status == http.StatusNotFound && api.Deleted != "":
		options = nil // the latest version was deleted: write a new one
	case errors.As(err, &api) && api.Status == http.StatusNotFound:
	default:
		return fmt.Errorf("secret %s: %w", ref, err)
	}
	var v any = value
	if strings.HasPrefix(strings.TrimSpace(value), "{") {
		var obj map[string]any
		if json.Unmarshal([]byte(value), &obj) == nil {
			v = obj
		}
	}
	data[key] = v
	in := map[string]any{"data": data}
	if options != nil {
		in["options"] = options
	}
	if err := o.call(ctx, http.MethodPost, target, in, nil, true); err != nil {
		return fmt.Errorf("secret %s: %w", ref, err)
	}
	o.mu.Lock()
	delete(o.cache, path)
	o.mu.Unlock()
	return nil
}

// ErrExists is returned by Create when the reference already holds a value.
var ErrExists = errors.New("a value is already stored there")

// Create writes value under a reference only if that key holds nothing
// yet: it never replaces a credential. The console creates secrets with it,
// so a person connecting a system cannot overwrite one already in use.
func (o *OpenBao) Create(ctx context.Context, ref, value string) error {
	path, key, err := parseRef(ref)
	if err != nil {
		return err
	}
	var cur struct {
		Data struct {
			Data map[string]any `json:"data"`
		} `json:"data"`
	}
	err = o.call(ctx, http.MethodGet, "/v1/"+o.cfg.Mount+"/data/"+path, nil, &cur, true)
	var api *APIError
	switch {
	case err == nil:
		if _, taken := cur.Data.Data[key]; taken {
			return fmt.Errorf("secret %s: %w", ref, ErrExists)
		}
	case errors.As(err, &api) && api.Status == http.StatusNotFound:
	default:
		return fmt.Errorf("secret %s: %w", ref, err)
	}
	// Store's check-and-set refuses a write if anyone wrote the secret
	// between this read and that write.
	return o.Store(ctx, ref, value)
}
