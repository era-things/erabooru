package api

import (
	"bytes"
	"net/http"
	"strings"
	"time"

	"era/booru/internal/assets"
	"github.com/gin-gonic/gin"
)

func RegisterStaticRoutes(r *gin.Engine, devMode bool) {
	fs := http.FS(assets.UI)
	serveStatic := func(c *gin.Context) {
		path := c.Request.URL.Path
		file, err := fs.Open("build" + path)
		if err != nil {
			c.AbortWithStatus(http.StatusNotFound)
			return
		}
		defer file.Close()
		info, err := file.Stat()
		if err != nil || !info.Mode().IsRegular() {
			c.AbortWithStatus(http.StatusNotFound)
			return
		}
		if !devMode && strings.HasPrefix(path, "/_app/immutable/") {
			c.Header("Cache-Control", "public, max-age=31536000, immutable")
		}
		http.ServeContent(c.Writer, c.Request, info.Name(), info.ModTime(), file)
	}
	r.GET("/_app/*filepath", serveStatic)
	r.HEAD("/_app/*filepath", serveStatic)
	r.GET("/favicon.png", serveStatic)
	r.HEAD("/favicon.png", serveStatic)

	index, err := assets.UI.ReadFile("build/index.html")
	r.NoRoute(func(c *gin.Context) {
		path, method := c.Request.URL.Path, c.Request.Method
		if err != nil || path == "/api" || path == "/files" ||
			strings.HasPrefix(path, "/api/") || strings.HasPrefix(path, "/files/") ||
			(method != http.MethodGet && method != http.MethodHead) {
			c.AbortWithStatus(http.StatusNotFound)
			return
		}
		c.Header("Content-Type", "text/html; charset=utf-8")
		c.Header("Cache-Control", "no-cache")
		http.ServeContent(c.Writer, c.Request, "index.html", time.Time{}, bytes.NewReader(index))
	})
}
