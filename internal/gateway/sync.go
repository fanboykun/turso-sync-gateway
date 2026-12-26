package gateway

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/fanboykun/turso-sync-gateway/internal/database"
	"github.com/fanboykun/turso-sync-gateway/internal/pipeline"
	"github.com/fanboykun/turso-sync-gateway/internal/sqlguard"
	"github.com/fanboykun/turso-sync-gateway/internal/store"
)

const (
	// maxPullRequestBytes bounds a pull request, which holds only revisions
	// and a page bitmap.
	maxPullRequestBytes = 8 << 20

	// stallTimeout is how long a client may go without sending or accepting data.
	stallTimeout = 30 * time.Second

	copyBufferSize = 64 << 10
)

func (g *Gateway) syncPipeline(w http.ResponseWriter, r *http.Request) error {
	c, t, err := g.authorizeSync(r, store.RoleOwner, store.RoleMember)
	if err != nil {
		return err
	}
	release, err := g.acquireSlot(r.Context(), t.ID)
	if err != nil {
		return err
	}
	defer release()

	body, err := readBody(w, r, g.cfg.Limits.MaxRequestBytes)
	if err != nil {
		return err
	}
	body, err = pipeline.Prepare(body, g.checkSQL)
	var refused *sqlguard.RefusedError
	switch {
	case errors.As(err, &refused):
		g.log.Warn("SQL refused", "tenant", t.Name, "client", c.ID, "reason", refused.Reason)
		return &apiError{http.StatusForbidden, "sql_not_allowed", refused.Error()}
	case errors.Is(err, pipeline.ErrMalformed):
		return badRequest(err.Error())
	case err != nil:
		return err
	}
	if !c.Pushed {
		if err := g.store.MarkPushed(r.Context(), c.ID); err != nil {
			return err
		}
	}

	resp, err := g.dbs.Push(r.Context(), t, r.Header, body)
	if err != nil {
		return err
	}
	defer resp.Close()
	if resp.Status != http.StatusOK {
		return relay(w, resp)
	}
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	out, err := pipeline.Finish(raw)
	if errors.Is(err, pipeline.ErrTransactionLeftOpen) {
		return &apiError{http.StatusConflict, "transaction_left_open", err.Error()}
	}
	if err != nil {
		return err
	}
	resp.Body, resp.Size = bytes.NewReader(out), int64(len(out))
	return relay(w, resp)
}

func (g *Gateway) syncPull(w http.ResponseWriter, r *http.Request) error {
	_, t, err := g.authorizeSync(r, store.RoleOwner, store.RoleMember, store.RoleReader)
	if err != nil {
		return err
	}
	release, err := g.acquireSlot(r.Context(), t.ID)
	if err != nil {
		return err
	}
	defer release()

	body, err := readBody(w, r, min(maxPullRequestBytes, g.cfg.Limits.MaxRequestBytes))
	if err != nil {
		return err
	}
	resp, err := g.dbs.Pull(r.Context(), t, r.Header, body)
	if err != nil {
		return err
	}
	defer resp.Close()
	return relay(w, resp)
}

// acquireSlot limits how many requests of one tenant are held at once, so that
// it cannot use up memory or crowd out other tenants.
func (g *Gateway) acquireSlot(ctx context.Context, tenantID string) (release func(), err error) {
	v, ok := g.slots.Load(tenantID)
	if !ok {
		v, _ = g.slots.LoadOrStore(tenantID, make(chan struct{}, g.cfg.Limits.MaxRequestsPerTenant))
	}
	slots := v.(chan struct{})
	timeout := time.NewTimer(stallTimeout)
	defer timeout.Stop()
	select {
	case slots <- struct{}{}:
		return func() { <-slots }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-timeout.C:
		return nil, &apiError{http.StatusServiceUnavailable, "busy", "too many requests in progress for this tenant"}
	}
}

// readBody reads the whole body before tursodb is involved, so a slow client
// cannot hold a tursodb connection.
func readBody(w http.ResponseWriter, r *http.Request, limit int64) ([]byte, error) {
	rc := http.NewResponseController(w)
	src := http.MaxBytesReader(w, r.Body, limit)
	var body bytes.Buffer
	for {
		if err := rc.SetReadDeadline(time.Now().Add(stallTimeout)); err != nil {
			return nil, err
		}
		_, err := io.CopyN(&body, src, copyBufferSize)
		if err == io.EOF {
			return body.Bytes(), rc.SetReadDeadline(time.Time{})
		}
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			return nil, err
		}
		if err != nil {
			return nil, badRequest("could not read the request body")
		}
	}
}

// relay sends the response. Once it has started, a failure can only end the
// connection, so it returns nil from then on.
func relay(w http.ResponseWriter, resp *database.Response) error {
	if resp.ContentType != "" {
		w.Header().Set("Content-Type", resp.ContentType)
	}
	w.Header().Set("Content-Length", strconv.FormatInt(resp.Size, 10))
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(resp.Status)
	rc := http.NewResponseController(w)
	for {
		rc.SetWriteDeadline(time.Now().Add(stallTimeout))
		if _, err := io.CopyN(w, resp.Body, copyBufferSize); err != nil {
			break
		}
	}
	rc.Flush()
	rc.SetWriteDeadline(time.Time{})
	return nil
}
