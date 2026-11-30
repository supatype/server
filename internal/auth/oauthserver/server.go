package oauthserver

import (
	"github.com/supatype/server/internal/auth/storage"
	"github.com/supatype/server/internal/auth/tokens"
	"github.com/supatype/server/internal/cimd"
	"github.com/supatype/server/internal/conf"
)

// Server represents the OAuth 2.1 server functionality
type Server struct {
	config       *conf.GlobalConfiguration
	db           *storage.Connection
	tokenService *tokens.Service

	// metadata fetches and caches Client ID Metadata Documents.
	metadata *cimd.Resolver
}

// NewServer creates a new OAuth server instance
func NewServer(config *conf.GlobalConfiguration, db *storage.Connection, tokenService *tokens.Service) *Server {
	return &Server{
		config:       config,
		db:           db,
		tokenService: tokenService,
		metadata:     cimd.NewResolver(),
	}
}
