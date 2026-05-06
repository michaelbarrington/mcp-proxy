package main

import (
	"context"
	"errors"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"golang.org/x/sync/errgroup"
)

type MiddlewareFunc func(http.Handler) http.Handler

func chainMiddleware(h http.Handler, middlewares ...MiddlewareFunc) http.Handler {
	for _, mw := range middlewares {
		h = mw(h)
	}
	return h
}

func newAuthMiddleware(tokens []string) MiddlewareFunc {
	tokenSet := make(map[string]struct{}, len(tokens))
	for _, token := range tokens {
		tokenSet[token] = struct{}{}
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if len(tokens) != 0 {
				token := r.Header.Get("Authorization")
				token = strings.TrimSpace(strings.TrimPrefix(token, "Bearer "))
				if token == "" {
					http.Error(w, "Unauthorized", http.StatusUnauthorized)
					return
				}
				if _, ok := tokenSet[token]; !ok {
					http.Error(w, "Unauthorized", http.StatusUnauthorized)
					return
				}
			}
			next.ServeHTTP(w, r)
		})
	}
}

func loggerMiddleware(prefix string) MiddlewareFunc {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			log.Printf("<%s> Request [%s] %s", prefix, r.Method, r.URL.Path)
			next.ServeHTTP(w, r)
		})
	}
}

func recoverMiddleware(prefix string) MiddlewareFunc {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			defer func() {
				if err := recover(); err != nil {
					log.Printf("<%s> Recovered from panic: %v", prefix, err)
					http.Error(w, "Internal Server Error", http.StatusInternalServerError)
				}
			}()
			next.ServeHTTP(w, r)
		})
	}
}

func startHTTPServer(config *Config) error {
	baseURL, uErr := url.Parse(config.McpProxy.BaseURL)
	if uErr != nil {
		return uErr
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	httpMux := http.NewServeMux()
	httpServer := &http.Server{
		Addr:    config.McpProxy.Addr,
		Handler: httpMux,
	}
	info := mcp.Implementation{
		Name: config.McpProxy.Name,
	}

	type clientEntry struct {
		name         string
		client       *Client
		server       *Server
		clientConfig *MCPClientConfigV2
	}

	var mu sync.Mutex
	var entries []clientEntry
	var eg errgroup.Group

	for name, clientConfig := range config.McpServers {
		if clientConfig.Options.Disabled {
			log.Printf("<%s> Disabled", name)
			continue
		}
		mcpClient, err := newMCPClient(name, clientConfig)
		if err != nil {
			return err
		}
		srv, err := newMCPServer(name, config.McpProxy, clientConfig)
		if err != nil {
			return err
		}
		eg.Go(func() error {
			log.Printf("<%s> Connecting", name)
			addErr := mcpClient.addToMCPServer(ctx, info, srv.mcpServer)
			if addErr != nil {
				log.Printf("<%s> Failed to add client to server: %v", name, addErr)
				if clientConfig.Options.PanicIfInvalid.OrElse(false) {
					return addErr
				}
				return nil
			}
			log.Printf("<%s> Connected", name)
			mu.Lock()
			entries = append(entries, clientEntry{name, mcpClient, srv, clientConfig})
			mu.Unlock()
			return nil
		})
	}

	if err := eg.Wait(); err != nil {
		return err
	}
	log.Printf("All clients initialized")

	for _, e := range entries {
		middlewares := []MiddlewareFunc{recoverMiddleware(e.name)}
		if e.clientConfig.Options.LogEnabled.OrElse(false) {
			middlewares = append(middlewares, loggerMiddleware(e.name))
		}
		if len(e.clientConfig.Options.AuthTokens) > 0 {
			middlewares = append(middlewares, newAuthMiddleware(e.clientConfig.Options.AuthTokens))
		}
		mcpRoute := path.Join(baseURL.Path, e.name)
		if !strings.HasPrefix(mcpRoute, "/") {
			mcpRoute = "/" + mcpRoute
		}
		if !strings.HasSuffix(mcpRoute, "/") {
			mcpRoute += "/"
		}
		log.Printf("<%s> Handling requests at %s", e.name, mcpRoute)
		httpMux.Handle(mcpRoute, chainMiddleware(e.server.handler, middlewares...))
		httpServer.RegisterOnShutdown(func() {
			log.Printf("<%s> Shutting down", e.name)
			_ = e.client.Close()
		})
	}

	if len(entries) > 0 {
		aggClientConfig := &MCPClientConfigV2{Options: config.McpProxy.Options}
		aggServer, err := newMCPServer("_all", config.McpProxy, aggClientConfig)
		if err != nil {
			return err
		}
		for _, e := range entries {
			if aErr := e.client.addPrefixedToolsToServer(ctx, aggServer.mcpServer, e.name+"_"); aErr != nil {
				log.Printf("<_all> Failed to aggregate tools from %s: %v", e.name, aErr)
			}
		}
		aggRoute := path.Join(baseURL.Path, "_all")
		if !strings.HasPrefix(aggRoute, "/") {
			aggRoute = "/" + aggRoute
		}
		if !strings.HasSuffix(aggRoute, "/") {
			aggRoute += "/"
		}
		aggMiddlewares := []MiddlewareFunc{recoverMiddleware("_all")}
		if config.McpProxy.Options.LogEnabled.OrElse(false) {
			aggMiddlewares = append(aggMiddlewares, loggerMiddleware("_all"))
		}
		if len(config.McpProxy.Options.AuthTokens) > 0 {
			aggMiddlewares = append(aggMiddlewares, newAuthMiddleware(config.McpProxy.Options.AuthTokens))
		}
		log.Printf("<_all> Handling requests at %s", aggRoute)
		httpMux.Handle(aggRoute, chainMiddleware(aggServer.handler, aggMiddlewares...))
	}

	go func() {
		log.Printf("Starting %s server", config.McpProxy.Type)
		log.Printf("%s server listening on %s", config.McpProxy.Type, config.McpProxy.Addr)
		hErr := httpServer.ListenAndServe()
		if hErr != nil && !errors.Is(hErr, http.ErrServerClosed) {
			log.Fatalf("Failed to start server: %v", hErr)
		}
	}()

	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, syscall.SIGINT, syscall.SIGTERM)

	<-sigChan
	log.Println("Shutdown signal received")

	shutdownCtx, shutdownCancel := context.WithTimeout(ctx, 5*time.Second)
	defer shutdownCancel()

	err := httpServer.Shutdown(shutdownCtx)
	if err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
