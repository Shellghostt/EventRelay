package integration

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/shellghostt/eventrelay/tests/testutil"
)

func TestM5KeyCreationMetadataHashFailureAndRetainedRecordCapacity(t *testing.T) {
	h := testutil.New(t)
	router := m5Router(t, h)
	owner := m5Tenant(t, router, "Key bounds", 500, 1000, 50)
	other := m5Tenant(t, router, "Wrong secret", 500, 1000, 50)
	wrong := owner.Value[:16] + other.Value[16:]
	m5Request(t, router, "GET", "/v1/api-keys", "", wrong, nil, 401)
	created := m5Request(t, router, "POST", "/v1/api-keys", `{"label":"another management key"}`, owner.Value, nil, 201)
	var createdKey struct {
		Value string `json:"value"`
	}
	if err := json.Unmarshal(created.Body.Bytes(), &createdKey); err != nil || len(createdKey.Value) != 59 {
		t.Fatal("ordinary key creation did not return its one-time value", err)
	}
	m5Request(t, router, "GET", "/v1/api-keys", "", createdKey.Value, nil, 200)
	for _, body := range []string{`{"label":null}`, `{"label":"bad\u0001"}`, `{"label":"` + strings.Repeat("x", 129) + `"}`, `{"tenant_id":"` + other.Tenant.ID.String() + `"}`, strings.Repeat(" ", 64<<10) + `{}`} {
		m5Request(t, router, "POST", "/v1/api-keys", body, owner.Value, nil, 422)
	}
	var hash []byte
	if err := h.SQL.QueryRow(t.Context(), `SELECT hash FROM api_keys WHERE id=$1`, owner.Key.ID).Scan(&hash); err != nil {
		t.Fatal(err)
	}
	defer clear(hash)
	for _, bad := range []string{"$argon2id$v=19$m=4294967295,t=3,p=1$bad$bad", strings.Repeat("x", 129)} {
		if _, err := h.SQL.Exec(t.Context(), `UPDATE api_keys SET hash=$2 WHERE id=$1`, owner.Key.ID, []byte(bad)); err != nil {
			t.Fatal(err)
		}
		m5Request(t, router, "GET", "/v1/api-keys", "", owner.Value, nil, 401)
	}
	if _, err := h.SQL.Exec(t.Context(), `UPDATE api_keys SET hash=$2 WHERE id=$1`, owner.Key.ID, hash); err != nil {
		t.Fatal(err)
	}
	if _, err := h.SQL.Exec(t.Context(), `INSERT INTO api_keys(tenant_id,prefix,hash,label) SELECT $1,'capacity-fixture-'||n,decode('00','hex'),'capacity' FROM generate_series(1,998) n`, owner.Tenant.ID); err != nil {
		t.Fatal(err)
	}
	m5Request(t, router, "GET", "/v1/api-keys?limit=201", "", owner.Value, nil, 422)
	w := m5Request(t, router, "GET", "/v1/api-keys?limit=200", "", owner.Value, nil, 200)
	var page struct {
		Keys []map[string]any `json:"api_keys"`
		Next string           `json:"next_cursor"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &page); err != nil || len(page.Keys) != 200 || page.Next == "" {
		t.Fatal("key metadata page did not preserve its bound", err)
	}
	if strings.Contains(w.Body.String(), createdKey.Value) {
		t.Fatal("the created value reappeared in a metadata list")
	}
	for _, key := range page.Keys {
		for _, private := range []string{"value", "hash", "salt"} {
			if _, exists := key[private]; exists {
				t.Fatal("key metadata exposed credential material")
			}
		}
	}
	m5Request(t, router, "POST", "/v1/api-keys", `{"label":"over capacity"}`, owner.Value, nil, 409)
	var retainedID string
	if err := h.SQL.QueryRow(t.Context(), `SELECT id::text FROM api_keys WHERE tenant_id=$1 AND id<>$2 LIMIT 1`, owner.Tenant.ID, owner.Key.ID).Scan(&retainedID); err != nil {
		t.Fatal(err)
	}
	m5Request(t, router, "DELETE", "/v1/api-keys/"+retainedID, "", owner.Value, nil, 204)
	m5Request(t, router, "POST", "/v1/api-keys", `{"label":"revoked records retain capacity"}`, owner.Value, nil, 409)
	var count int
	if err := h.SQL.QueryRow(t.Context(), `SELECT count(*) FROM api_keys WHERE tenant_id=$1`, owner.Tenant.ID).Scan(&count); err != nil || count != 1000 {
		t.Fatal("tenant key record cap changed", count, err)
	}
	m5Request(t, router, "GET", "/v1/api-keys?cursor="+page.Next, "", other.Value, nil, 422)
	t.Log("malformed/wrong-secret authentication rejected; 200-row metadata pages; 1,000 retained-key cap including revoked records")
}
