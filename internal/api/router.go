// Package api exposes the FeatherNest REST API.
package api

import (
	"context"
	"crypto/subtle"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/apex/log"
	"github.com/gin-gonic/gin"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/mythicalltd/feathernest/internal/config"
	"github.com/mythicalltd/feathernest/internal/manager"
	"github.com/mythicalltd/feathernest/internal/metrics"
	"github.com/mythicalltd/feathernest/internal/store"
	"github.com/mythicalltd/feathernest/internal/system"
)

// Server holds the HTTP handlers.
type Server struct {
	m   *manager.Manager
	cfg *config.Configuration
}

// New builds the gin engine.
func New(m *manager.Manager) *gin.Engine {
	cfg := m.Config()
	if !cfg.Debug {
		gin.SetMode(gin.ReleaseMode)
	}
	s := &Server{m: m, cfg: cfg}
	r := gin.New()
	r.Use(gin.Recovery(), requestLogger())
	_ = r.SetTrustedProxies(nil)

	r.GET("/health", func(c *gin.Context) { c.JSON(http.StatusOK, gin.H{"status": "ok", "version": system.Version}) })

	if cfg.Metrics.Enabled {
		h := gin.WrapH(promhttp.HandlerFor(metrics.Registry(m), promhttp.HandlerOpts{}))
		if cfg.Metrics.RequireAuth {
			r.GET("/metrics", s.auth(), h)
		} else {
			r.GET("/metrics", h)
		}
	}

	api := r.Group("/api", s.auth())
	api.GET("/system", s.system)
	api.GET("/instances", s.listInstances)
	api.POST("/instances", s.createInstance)
	api.GET("/servers/:server/instances", s.listServerInstances)
	api.DELETE("/servers/:server/instances", s.deleteServerInstances)

	inst := api.Group("/instances/:id")
	inst.GET("", s.getInstance)
	inst.PATCH("", s.updateInstance)
	inst.DELETE("", s.deleteInstance)
	inst.POST("/power", s.power)
	inst.POST("/rotate-password", s.rotatePassword)
	inst.GET("/logs", s.logs)
	inst.GET("/backups", s.listBackups)
	inst.POST("/backup", s.createBackup)
	inst.POST("/backups", s.createBackup)
	inst.GET("/backups/:backup/download", s.downloadBackup)
	inst.DELETE("/backups/:backup", s.deleteBackup)
	inst.POST("/restore", s.restore)
	return r
}

func requestLogger() gin.HandlerFunc {
	return func(c *gin.Context) {
		start := time.Now()
		c.Next()
		log.WithFields(log.Fields{
			"method": c.Request.Method,
			"path":   c.FullPath(),
			"status": c.Writer.Status(),
			"ms":     time.Since(start).Milliseconds(),
			"ip":     c.ClientIP(),
		}).Debug("request")
	}
}

// auth checks the bearer token and the optional IP allow list.
func (s *Server) auth() gin.HandlerFunc {
	var nets []*net.IPNet
	for _, entry := range s.cfg.API.TrustedIPs {
		if !strings.Contains(entry, "/") {
			if strings.Contains(entry, ":") {
				entry += "/128"
			} else {
				entry += "/32"
			}
		}
		if _, n, err := net.ParseCIDR(entry); err == nil {
			nets = append(nets, n)
		}
	}
	want := []byte(s.cfg.TokenID + "." + s.cfg.Token)
	return func(c *gin.Context) {
		if len(nets) > 0 {
			ip := net.ParseIP(c.ClientIP())
			allowed := false
			for _, n := range nets {
				if ip != nil && n.Contains(ip) {
					allowed = true
					break
				}
			}
			if !allowed {
				c.AbortWithStatusJSON(http.StatusForbidden, errBody("this address may not use the API"))
				return
			}
		}
		parts := strings.SplitN(c.GetHeader("Authorization"), " ", 2)
		if len(parts) != 2 || parts[0] != "Bearer" || parts[1] == "" ||
			subtle.ConstantTimeCompare([]byte(parts[1]), want) != 1 {
			c.Header("WWW-Authenticate", "Bearer")
			c.AbortWithStatusJSON(http.StatusUnauthorized, errBody("missing or invalid token"))
			return
		}
		c.Next()
	}
}

func errBody(msg string) gin.H { return gin.H{"error": msg} }

// fail maps manager errors to HTTP responses.
func fail(c *gin.Context, err error) {
	status := http.StatusInternalServerError
	switch {
	case errors.Is(err, store.ErrNotFound), errors.Is(err, manager.ErrBackupNotFound):
		status = http.StatusNotFound
	case errors.Is(err, manager.ErrInvalid):
		status = http.StatusUnprocessableEntity
	case errors.Is(err, manager.ErrBusy), errors.Is(err, manager.ErrConflict), errors.Is(err, manager.ErrNotRunning):
		status = http.StatusConflict
	case errors.Is(err, manager.ErrCapacity):
		status = http.StatusInsufficientStorage
	case errors.Is(err, context.DeadlineExceeded):
		status = http.StatusGatewayTimeout
	}
	if status == http.StatusInternalServerError {
		log.WithError(err).WithField("path", c.FullPath()).Error("request failed")
	}
	c.AbortWithStatusJSON(status, errBody(err.Error()))
}

// InstanceView is what the API returns for an instance. The engine's root
// password is never included.
type InstanceView struct {
	ID          string             `json:"id"`
	ServerUUID  string             `json:"server_uuid"`
	Name        string             `json:"name"`
	Engine      string             `json:"engine"`
	Image       string             `json:"image"`
	State       string             `json:"state"`
	StateReason string             `json:"state_reason,omitempty"`
	Exposure    string             `json:"exposure"`
	Limits      config.Limits      `json:"limits"`
	Connection  manager.Connection `json:"connection"`
	Stats       *manager.Stats     `json:"stats,omitempty"`
	Backups     int                `json:"backups"`
	CreatedAt   time.Time          `json:"created_at"`
	UpdatedAt   time.Time          `json:"updated_at"`
}

func (s *Server) view(c *gin.Context, inst *store.Instance, withStats bool) InstanceView {
	v := InstanceView{
		ID: inst.ID, ServerUUID: inst.ServerUUID, Name: inst.Name, Engine: inst.Engine, Image: inst.Image,
		State: inst.State, StateReason: inst.StateReason, Exposure: inst.Exposure, Limits: inst.Limits,
		Connection: s.m.ConnectionFor(inst), CreatedAt: inst.CreatedAt, UpdatedAt: inst.UpdatedAt,
	}
	for _, b := range inst.Backups {
		if b.Completed {
			v.Backups++
		}
	}
	if withStats {
		st := s.m.CachedStats(c.Request.Context(), inst, 5*time.Second)
		v.Stats = &st
	}
	return v
}

func wantWait(c *gin.Context) bool {
	w := c.DefaultQuery("wait", "true")
	return w != "false" && w != "0"
}

func (s *Server) system(c *gin.Context) {
	insts := s.m.List("")
	counts := map[string]int{}
	for _, i := range insts {
		counts[i.Engine]++
	}
	engines := gin.H{}
	for _, name := range config.AllEngines {
		spec := s.cfg.Engines[name]
		allowed := append([]string{spec.Image}, spec.Allowed...)
		engines[name] = gin.H{"enabled": spec.Enabled, "image": spec.Image, "allowed_images": allowed, "instances": counts[name]}
	}
	c.JSON(http.StatusOK, gin.H{
		"version":    system.Version,
		"uuid":       s.cfg.UUID,
		"instances":  len(insts),
		"engines":    engines,
		"quota_mode": s.cfg.System.QuotaMode,
		"ports": gin.H{
			"start": s.cfg.Ports.Start, "end": s.cfg.Ports.End, "size": s.m.PortPoolSize(),
			"used": len(s.m.Store().UsedPorts()), "public_host": s.cfg.PublicHost(),
		},
		"limits":          gin.H{"default": s.cfg.Limits.Default, "max": s.cfg.Limits.Max, "max_instances": s.cfg.Limits.MaxInstances},
		"private_network": s.cfg.Docker.PrivateNetwork,
		"s3_backups":      s.cfg.Backups.S3.Enabled,
		"system":          system.Info(),
	})
}

func (s *Server) listInstances(c *gin.Context) {
	s.respondList(c, c.Query("server"))
}

func (s *Server) listServerInstances(c *gin.Context) {
	s.respondList(c, c.Param("server"))
}

func (s *Server) respondList(c *gin.Context, server string) {
	withStats := c.Query("stats") == "1" || c.Query("stats") == "true"
	out := []InstanceView{}
	for _, inst := range s.m.List(server) {
		out = append(out, s.view(c, inst, withStats))
	}
	c.JSON(http.StatusOK, gin.H{"data": out})
}

func (s *Server) createInstance(c *gin.Context) {
	var req manager.CreateRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		fail(c, manager.Invalid("%v", err))
		return
	}
	wait := wantWait(c)
	inst, err := s.m.Create(c.Request.Context(), req, wait)
	if err != nil {
		fail(c, err)
		return
	}
	status := http.StatusCreated
	if !wait {
		status = http.StatusAccepted
	}
	c.JSON(status, s.view(c, inst, false))
}

func (s *Server) getInstance(c *gin.Context) {
	inst, err := s.m.Get(c.Param("id"))
	if err != nil {
		fail(c, err)
		return
	}
	c.JSON(http.StatusOK, s.view(c, inst, true))
}

func (s *Server) updateInstance(c *gin.Context) {
	var req manager.UpdateRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		fail(c, manager.Invalid("%v", err))
		return
	}
	inst, err := s.m.Update(c.Request.Context(), c.Param("id"), req)
	if err != nil {
		fail(c, err)
		return
	}
	c.JSON(http.StatusOK, s.view(c, inst, false))
}

func (s *Server) deleteInstance(c *gin.Context) {
	keep := c.Query("keep_backups") == "1" || c.Query("keep_backups") == "true"
	if err := s.m.Delete(c.Request.Context(), c.Param("id"), keep); err != nil {
		fail(c, err)
		return
	}
	c.Status(http.StatusNoContent)
}

func (s *Server) deleteServerInstances(c *gin.Context) {
	keep := c.Query("keep_backups") == "1" || c.Query("keep_backups") == "true"
	deleted, err := s.m.DeleteServer(c.Request.Context(), c.Param("server"), keep)
	if deleted == nil {
		deleted = []string{}
	}
	if err != nil {
		c.JSON(http.StatusMultiStatus, gin.H{"deleted": deleted, "error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"deleted": deleted})
}

func (s *Server) power(c *gin.Context) {
	var req struct {
		Action string `json:"action" binding:"required"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		fail(c, manager.Invalid("action is required"))
		return
	}
	inst, err := s.m.Power(c.Request.Context(), c.Param("id"), req.Action)
	if err != nil {
		fail(c, err)
		return
	}
	c.JSON(http.StatusOK, s.view(c, inst, false))
}

func (s *Server) rotatePassword(c *gin.Context) {
	var req struct {
		Password string `json:"password"`
	}
	if c.Request.ContentLength > 0 {
		if err := c.ShouldBindJSON(&req); err != nil {
			fail(c, manager.Invalid("%v", err))
			return
		}
	}
	inst, err := s.m.RotatePassword(c.Request.Context(), c.Param("id"), req.Password)
	if err != nil {
		fail(c, err)
		return
	}
	c.JSON(http.StatusOK, s.view(c, inst, false))
}

type flushWriter struct {
	w gin.ResponseWriter
}

func (f flushWriter) Write(p []byte) (int, error) {
	n, err := f.w.Write(p)
	f.w.Flush()
	return n, err
}

func (s *Server) logs(c *gin.Context) {
	tail := c.DefaultQuery("tail", "200")
	if tail != "all" {
		if n, err := strconv.Atoi(tail); err != nil || n < 0 || n > 10000 {
			fail(c, manager.Invalid("tail must be 0-10000 or all"))
			return
		}
	}
	follow := c.Query("follow") == "1" || c.Query("follow") == "true"
	if _, err := s.m.Get(c.Param("id")); err != nil {
		fail(c, err)
		return
	}
	c.Header("Content-Type", "text/plain; charset=utf-8")
	c.Header("X-Content-Type-Options", "nosniff")
	c.Header("Cache-Control", "no-cache")
	c.Header("X-Accel-Buffering", "no")
	c.Status(http.StatusOK)
	var w io.Writer = c.Writer
	if follow {
		w = flushWriter{c.Writer}
	}
	if err := s.m.Logs(c.Request.Context(), c.Param("id"), tail, follow, w); err != nil {
		_, _ = io.WriteString(c.Writer, "\n[feathernest] "+err.Error()+"\n")
	}
}

func (s *Server) listBackups(c *gin.Context) {
	b, err := s.m.Backups(c.Param("id"))
	if err != nil {
		fail(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": b})
}

func (s *Server) createBackup(c *gin.Context) {
	wait := wantWait(c)
	b, err := s.m.Backup(c.Request.Context(), c.Param("id"), wait)
	if err != nil {
		fail(c, err)
		return
	}
	status := http.StatusCreated
	if !wait {
		status = http.StatusAccepted
	}
	c.JSON(status, b)
}

func (s *Server) downloadBackup(c *gin.Context) {
	p, err := s.m.BackupPath(c.Param("id"), c.Param("backup"))
	if err != nil {
		fail(c, err)
		return
	}
	if _, err := os.Stat(p); err != nil {
		fail(c, manager.ErrBackupNotFound)
		return
	}
	c.FileAttachment(p, c.Param("id")+"-"+filepath.Base(p))
}

func (s *Server) deleteBackup(c *gin.Context) {
	if err := s.m.DeleteBackup(c.Request.Context(), c.Param("id"), c.Param("backup")); err != nil {
		fail(c, err)
		return
	}
	c.Status(http.StatusNoContent)
}

// restore accepts JSON {"backup_id": "..."} or a gzip archive as the body.
func (s *Server) restore(c *gin.Context) {
	ct := c.ContentType()
	var (
		inst *store.Instance
		err  error
	)
	if ct == "application/gzip" || ct == "application/x-gzip" || ct == "application/octet-stream" {
		body := http.MaxBytesReader(c.Writer, c.Request.Body, s.cfg.API.MaxBodyMB*1024*1024)
		inst, err = s.m.Restore(c.Request.Context(), c.Param("id"), "", body)
	} else {
		var req struct {
			BackupID string `json:"backup_id" binding:"required"`
		}
		if err := c.ShouldBindJSON(&req); err != nil {
			fail(c, manager.Invalid("backup_id is required"))
			return
		}
		inst, err = s.m.Restore(c.Request.Context(), c.Param("id"), req.BackupID, nil)
	}
	if err != nil {
		fail(c, err)
		return
	}
	c.JSON(http.StatusOK, s.view(c, inst, false))
}
