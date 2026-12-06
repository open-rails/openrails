package openrails // want package:"links heavy dep .*github.com/jackc/pgx/v5/pgxpool"

import (
	_ "github.com/jackc/pgx/v5/pgxpool"    // want "root thin-client links forbidden dependency pgx"
	_ "github.com/open-rails/authkit/auth" // want "root thin-client links forbidden dependency authkit"
	_ "github.com/open-rails/openrails/internal/logx"
	_ "github.com/open-rails/openrails/internal/store" // want "root thin-client links forbidden dependency pgx"
)
