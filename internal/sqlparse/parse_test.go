package sqlparse

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
)

// describe gives a statement a compact form so that the table stays readable.
func describe(s Statement) string {
	out := string(s.Kind)
	add := func(format string, args ...any) { out += " " + fmt.Sprintf(format, args...) }
	list := func(label string, items []string) {
		if len(items) > 0 {
			add("%s=%s", label, strings.Join(items, ","))
		}
	}
	if s.Reason != "" {
		return out + ": " + s.Reason
	}
	if s.Table != "" {
		add("%s", s.Table)
	}
	list("read", s.Read)
	list("where", s.Where)
	list("write", s.Write)
	list("atomic", s.Atomic)
	for _, c := range slices.Sorted(maps.Keys(s.Keys)) {
		add("key:%s=%s", c, s.Keys[c])
	}
	for _, row := range s.Inserted {
		for _, c := range slices.Sorted(maps.Keys(row)) {
			add("ins:%s=%s", c, row[c])
		}
	}
	for _, name := range slices.Sorted(maps.Keys(s.Outputs)) {
		if s.Outputs[name] != name {
			add("out:%s=%s", name, s.Outputs[name])
		}
	}
	if s.Lock != "" {
		add("lock=%s", s.Lock)
	}
	if s.ChecksExistence {
		add("exists")
	}
	if s.Isolation != "" {
		add("isolation=%q", s.Isolation)
	}
	return out
}

func TestParse(t *testing.T) {
	tests := []struct{ sql, want string }{
		// Reads.
		{`SELECT used FROM coupons WHERE code = 'SAVE50'`, `select coupons read=code,used where=code key:code='SAVE50'`},
		{`SELECT used, discount FROM coupons WHERE code = $1`, `select coupons read=code,discount,used where=code key:code=$1`},
		{`SELECT * FROM coupons WHERE code = $1`, `select coupons read=*,code where=code key:code=$1`},
		{`SELECT * FROM coupons`, `select coupons read=*`},
		{`SELECT "coupons"."used" FROM "coupons" WHERE "coupons"."id" = 5 LIMIT 1`, `select coupons read=id,used where=id key:id='5'`},
		{`SELECT c.used AS c_used FROM coupons c WHERE c.id = $1::int`, `select coupons read=id,used where=id key:id=$1 out:c_used=used`},
		{`SELECT v FROM public.t WHERE id = 1`, `select t read=id,v where=id key:id='1'`},
		{`SELECT v FROM other.t WHERE id = 1`, `select other.t read=id,v where=id key:id='1'`},
		{`SELECT v FROM t WHERE $1 = id AND tenant = 7`, `select t read=id,tenant,v where=id,tenant key:id=$1 key:tenant='7'`},
		{`SELECT v FROM t WHERE id IN ($1)`, `select t read=id,v where=id key:id=$1`},
		{`SELECT v FROM t WHERE id IN ($1, $2)`, `select t read=id,v where=id`},
		{`SELECT v FROM t WHERE id = ANY($1)`, `select t read=id,v where=id`},
		{`SELECT v FROM t WHERE id = $1 OR v = 2`, `select t read=id,v where=id,v`},
		{`SELECT v FROM t WHERE id = $1 AND (v > 2 OR w IS NULL)`, `select t read=id,v,w where=id,v,w key:id=$1`},
		{`SELECT v FROM t WHERE id = other_id`, `select t read=id,other_id,v where=id,other_id`},
		{`SELECT v FROM t WHERE lower(name) = $1`, `select t read=name,v where=name`},
		{`SELECT v FROM t WHERE ok = true AND off = 'false'`, `select t read=off,ok,v where=off,ok key:off='f' key:ok='t'`},
		{`SELECT id FROM t WHERE a = 1 ORDER BY b DESC LIMIT 10`, `select t read=a,b,id where=a key:a='1'`},
		{`SELECT count(*) FROM doctors WHERE shift_id = $1 AND on_call`, `select doctors read=on_call,shift_id where=on_call,shift_id key:shift_id=$1 exists`},
		{`SELECT COUNT(id) FROM t`, `select t read=id exists`},
		{`SELECT max(v) FROM t`, `select t read=v`},
		{`SELECT EXISTS(SELECT 1 FROM users WHERE username = $1)`, `select users read=username where=username key:username=$1 exists`},
		{`SELECT 1 AS one FROM users WHERE username = $1 LIMIT 1`, `select users read=username where=username key:username=$1`},
		{`SELECT v FROM t WHERE id = 1 FOR UPDATE`, `select t read=id,v where=id key:id='1' lock=update`},
		{`SELECT v FROM t WHERE id = 1 FOR NO KEY UPDATE NOWAIT`, `select t read=id,v where=id key:id='1' lock=no key update`},
		{`SELECT v FROM t WHERE id = 1 FOR SHARE`, `select t read=id,v where=id key:id='1' lock=share`},
		{`SELECT v FROM t WHERE id = 1 FOR UPDATE SKIP LOCKED`, `select t read=id,v where=id key:id='1' lock=update`},
		// Writes.
		{`UPDATE coupons SET used = true WHERE code = $1`, `update coupons where=code write=used key:code=$1`},
		{`UPDATE coupons SET used = true WHERE code = $1 AND used = false`, `update coupons where=code,used write=used key:code=$1 key:used='f'`},
		{`UPDATE products SET stock = stock - 1 WHERE id = $1 AND stock > 0`, `update products read=stock where=id,stock write=stock atomic=stock key:id=$1`},
		{`UPDATE t SET a = b + 1, c = COALESCE(c, 0) + 1, d = now() WHERE id = 1`, `update t read=b,c where=id write=a,c,d atomic=c key:id='1'`},
		{`UPDATE t SET (a, b) = (1, 2) WHERE id = 1`, `update t where=id write=a,b key:id='1'`},
		{`UPDATE t SET a = 1 WHERE id = 1 RETURNING b`, `update t read=b where=id write=a key:id='1'`},
		{`UPDATE ONLY "t" SET "a" = NULL`, `update t write=a`},
		{`DELETE FROM t WHERE id = $1`, `delete t where=id write=* key:id=$1`},
		{`INSERT INTO users (username, n) VALUES ($1, 5) RETURNING id`, `insert users read=id write=n,username ins:n='5' ins:username=$1`},
		{`INSERT INTO t (a, b) VALUES (1, now()), ($1, DEFAULT)`, `insert t write=a,b ins:a='1' ins:a=$1`},
		{`INSERT INTO t VALUES (1)`, `insert t write=*`},
		{`INSERT INTO t DEFAULT VALUES`, `insert t write=*`},
		{`INSERT INTO t (a) VALUES (-5) ON CONFLICT DO NOTHING`, `insert t write=a ins:a='-5'`},
		// Not understood, and reported as such.
		{`SELECT a.v FROM a JOIN b ON a.id = b.a_id`, `unknown: join`},
		{`SELECT v FROM a, b`, `unknown: join`},
		{`SELECT v FROM (SELECT v FROM t) s`, `unknown: subquery`},
		{`SELECT v FROM t WHERE id = (SELECT max(id) FROM t)`, `unknown: subquery`},
		{`SELECT v FROM generate_series(1, 3) v`, `unknown: function in FROM`},
		{`WITH x AS (SELECT 1) SELECT * FROM x`, `unknown: WITH`},
		{`SELECT v FROM t UNION SELECT v FROM u`, `unknown: set operation`},
		{`UPDATE a SET v = b.v FROM b WHERE a.id = b.id`, `unknown: join`},
		{`DELETE FROM a USING b WHERE a.id = b.id`, `unknown: join`},
		{`INSERT INTO t (a) SELECT a FROM u`, `unknown: INSERT from SELECT`},
		{`MERGE INTO t USING u ON t.id = u.id WHEN MATCHED THEN DELETE`, `unknown: MERGE`},
		{`SELEC 1`, `unknown: syntax error`},
		{``, `unknown: no SQL`},
		// Transaction control and everything else.
		{`BEGIN`, `begin`},
		{`START TRANSACTION ISOLATION LEVEL REPEATABLE READ`, `begin isolation="repeatable read"`},
		{`begin isolation level serializable`, `begin isolation="serializable"`},
		{`SET TRANSACTION ISOLATION LEVEL SERIALIZABLE`, `set_txn isolation="serializable"`},
		{`SET SESSION CHARACTERISTICS AS TRANSACTION ISOLATION LEVEL SERIALIZABLE`, `set_session isolation="serializable"`},
		{`SET default_transaction_isolation TO 'repeatable read'`, `set_session isolation="repeatable read"`},
		{`COMMIT`, `end`},
		{`ROLLBACK`, `end`},
		{`SAVEPOINT a`, `savepoint`},
		{`ROLLBACK TO SAVEPOINT a`, `savepoint`},
		{`SET search_path = x`, `other`},
		{`CREATE TABLE t (id int)`, `other`},
		{`SELECT pg_advisory_xact_lock(1)`, `other`},
	}
	for _, tt := range tests {
		t.Run(tt.sql, func(t *testing.T) {
			if got := describe(Parse(tt.sql, 0)); got != tt.want {
				t.Errorf("\n got %s\nwant %s", got, tt.want)
			}
		})
	}
	if len(tests) < 30 {
		t.Errorf("only %d shapes are covered", len(tests))
	}
}

func TestParsePicksThePart(t *testing.T) {
	const sql = `SELECT v FROM t; UPDATE t SET v = 1 WHERE id = 2;`
	if got := Parse(sql, 1); got.Kind != Update || got.SQL != "UPDATE t SET v = 1 WHERE id = 2" {
		t.Errorf("part 1 = %+v", got)
	}
	if got := Parse(sql, 2); got.Kind != Unknown {
		t.Errorf("part 2 = %+v, want unknown", got)
	}
}

func TestFingerprintIgnoresValuesAndTags(t *testing.T) {
	a := Parse(`SELECT v FROM t WHERE id = 1 /*req='a'*/`, 0)
	b := Parse(`SELECT v FROM t WHERE id = $1 /*req='b'*/`, 0)
	c := Parse(`SELECT w FROM t WHERE id = 1`, 0)
	if a.Fingerprint != b.Fingerprint || a.Fingerprint == c.Fingerprint || a.Fingerprint == "" {
		t.Errorf("fingerprints: %q %q %q", a.Fingerprint, b.Fingerprint, c.Fingerprint)
	}
}

func TestParseTag(t *testing.T) {
	tests := []struct {
		name, sql string
		want      Tag
		rest      string
	}{
		{"at the end", `SELECT 1 /*route='%2Fcoupons%2Fredeem',req='a81f'*/`, Tag{"/coupons/redeem", "a81f"}, "SELECT 1"},
		{"before a semicolon", `SELECT 1 /*req='a'*/;`, Tag{"", "a"}, "SELECT 1"},
		{"at the start", `/*route='x',req='a'*/ SELECT 1`, Tag{"x", "a"}, "SELECT 1"},
		{"other keys and spaces", `SELECT 1 /* db_driver='pg', req='a' , route='r' */`, Tag{"r", "a"}, "SELECT 1"},
		{"escaped quote and comma", `SELECT 1 /*route='a%2C\'b',req='1%27'*/`, Tag{"a,'b", "1'"}, "SELECT 1"},
		{"ordinary comment", `SELECT 1 /* hello */`, Tag{}, `SELECT 1 /* hello */`},
		{"no comment", `SELECT 1`, Tag{}, `SELECT 1`},
		{"inside a string", `SELECT '/*req=''a''*/'`, Tag{}, `SELECT '/*req=''a''*/'`},
		{"invalid escape keeps the raw value", `SELECT 1 /*req='%zz'*/`, Tag{"", "%zz"}, "SELECT 1"},
		{"unterminated value", `SELECT 1 /*req='a*/`, Tag{}, `SELECT 1 /*req='a*/`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, rest := ParseTag(tt.sql)
			if got != tt.want || rest != tt.rest {
				t.Errorf("got %+v, %q; want %+v, %q", got, rest, tt.want, tt.rest)
			}
		})
	}
}

func FuzzParseTag(f *testing.F) {
	f.Add(`SELECT 1 /*route='%2F',req='a'*/`)
	f.Add(`/*/`)
	f.Fuzz(func(t *testing.T, sql string) {
		tag, rest := ParseTag(sql)
		if tag == (Tag{}) && rest != sql {
			t.Errorf("untagged SQL changed from %q to %q", sql, rest)
		}
	})
}

func FuzzParse(f *testing.F) {
	f.Add(`SELECT v FROM t WHERE id = 1`)
	f.Add(`UPDATE t SET a = a + 1 WHERE id IN (1)`)
	f.Add(`INSERT INTO t (a) VALUES (1), (2)`)
	f.Fuzz(func(_ *testing.T, sql string) { Parse(sql, 0) })
}
