CREATE TABLE IF NOT EXISTS article_previews (
  -- 32 random bytes, base64url without padding. The token IS the credential:
  -- the public site reads a preview by token alone, unauthenticated, so it is
  -- never guessable and never derived from the article.
  token CHAR(43) CHARACTER SET ascii COLLATE ascii_bin NOT NULL PRIMARY KEY,
  -- The article being edited, or NULL for one that has not been created yet.
  -- Informational only: the snapshot is self-contained.
  article_id BIGINT NULL,
  -- The editor's unsaved state, already resolved into what the public article
  -- endpoint would serve (authors by name and slug, not ids). JSON.
  snapshot LONGTEXT NOT NULL,
  created_by VARCHAR(255) NOT NULL DEFAULT '',
  created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
  -- UTC, written by the CMS. Expired rows are unreadable and are swept on the
  -- next insert.
  expires_at DATETIME NOT NULL,
  INDEX idx_article_previews_expires (expires_at)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4
