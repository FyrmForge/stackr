DELETE FROM settings WHERE key = 'tailscale.panel_pause' OR key GLOB 'problem.xconn.*.panel_paused';
