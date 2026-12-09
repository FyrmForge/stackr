-- The commit a push release was cut from and the repo it lives in. A tile
-- build's push moves no config pin, so the config pin's commit would show the
-- old one. '' = not recorded (a release cut before this, any non-push kind):
-- the config pin's commit shows instead.
ALTER TABLE releases ADD COLUMN commit_sha TEXT NOT NULL DEFAULT '';
ALTER TABLE releases ADD COLUMN commit_repo TEXT NOT NULL DEFAULT '';
