package account

import (
	"database/sql"
	"encoding/json"
	"errors"
	"time"
)

// SessionKey 是会话在 settings 表里的键。
const SessionKey = "cloud_session"

// Store 读写会话的那一个键。Set 的值是 encode 的结果，Delete 表示没有会话。
type Store interface {
	Get(key string) (string, error)
	Set(key, value string) error
	Delete(key string) error
}

// SQLStore 把会话存进 settings 表（数据库本身是加密的）。
type SQLStore struct{ db *sql.DB }

func NewSQLStore(db *sql.DB) *SQLStore { return &SQLStore{db: db} }

func (s *SQLStore) Get(key string) (string, error) {
	var v string
	err := s.db.QueryRow(`SELECT value FROM settings WHERE "key" = ?`, key).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return v, err
}

func (s *SQLStore) Set(key, value string) error {
	_, err := s.db.Exec(`INSERT INTO settings ("key", value) VALUES (?, ?) ON CONFLICT ("key") DO UPDATE SET value = excluded.value`, key, value)
	return err
}

func (s *SQLStore) Delete(key string) error {
	_, err := s.db.Exec(`DELETE FROM settings WHERE "key" = ?`, key)
	return err
}

// record 是 cloud_session 的存储格式：一个带 kind 标签的 JSON 对象，各 kind 只用自己的字段。
//
//	{"kind":"pending","state":"…","codeVerifier":"…","createdAt":"RFC3339"}
//	{"kind":"signedIn","accessToken":"…","expiresAt":"RFC3339","userId":"…","email":"…"}
//
// signedOut 不存（键不存在）。
type record struct {
	Kind         Kind       `json:"kind"`
	State        string     `json:"state,omitempty"`
	CodeVerifier string     `json:"codeVerifier,omitempty"`
	CreatedAt    *time.Time `json:"createdAt,omitempty"`
	AccessToken  string     `json:"accessToken,omitempty"`
	ExpiresAt    *time.Time `json:"expiresAt,omitempty"`
	UserID       string     `json:"userId,omitempty"`
	Email        string     `json:"email,omitempty"`
}

// encode 把状态编成存储值；SignedOut 返回空串，表示不存。
func encode(s State) (string, error) {
	var r record
	switch v := s.(type) {
	case Pending:
		t := v.CreatedAt.UTC()
		r = record{Kind: KindPending, State: v.State, CodeVerifier: v.CodeVerifier, CreatedAt: &t}
	case SignedIn:
		t := v.ExpiresAt.UTC()
		r = record{Kind: KindSignedIn, AccessToken: v.AccessToken, ExpiresAt: &t, UserID: v.UserID, Email: v.Email}
	default:
		return "", nil
	}
	b, err := json.Marshal(r)
	return string(b), err
}

// decode 解析存储值。空串是 SignedOut；格式不对、kind 未知、必填字段缺失都返回错误（不含存储值本身）。
func decode(raw string) (State, error) {
	if raw == "" {
		return SignedOut{}, nil
	}
	var r record
	if err := json.Unmarshal([]byte(raw), &r); err != nil {
		return nil, errors.New("会话记录不是合法 JSON")
	}
	switch r.Kind {
	case KindPending:
		if r.State == "" || r.CodeVerifier == "" || r.CreatedAt == nil {
			return nil, errors.New("pending 会话缺字段")
		}
		return Pending{State: r.State, CodeVerifier: r.CodeVerifier, CreatedAt: *r.CreatedAt}, nil
	case KindSignedIn:
		if r.AccessToken == "" || r.ExpiresAt == nil || r.UserID == "" {
			return nil, errors.New("signedIn 会话缺字段")
		}
		return SignedIn{AccessToken: r.AccessToken, ExpiresAt: *r.ExpiresAt, UserID: r.UserID, Email: r.Email}, nil
	}
	return nil, errors.New("未知的会话类型")
}
