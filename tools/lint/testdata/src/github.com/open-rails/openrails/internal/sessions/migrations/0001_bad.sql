-- set_config(..., false) in a comment is fine.
CREATE FUNCTION f() RETURNS void AS $$ SELECT set_config('a', 'b', false) $$ LANGUAGE sql;
