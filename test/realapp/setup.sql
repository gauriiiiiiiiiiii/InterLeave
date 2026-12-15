-- Turns on Redmine's REST API and lets the default admin use it.
INSERT INTO settings (name, value, updated_on) VALUES ('rest_api_enabled', '1', now());
UPDATE users SET must_change_passwd = false WHERE login = 'admin';
