// Package accountdeletion は「このユーザーのアカウントは削除中・削除済み」という Redis の印を扱う。
//
// アカウント削除（auth-service）は、投稿を消し始める前にこの印を付ける。各アップロード API は、
// 投稿の行を作った直後にこの印を確かめ、付いていれば作った行を自分で消して断る。
// こうすると、削除の最中に届いた（認証は削除前に通っていた）アップロードが、
// 消えたユーザーの投稿として残ることがない。
//   - 行を作ったのが削除の行一覧の取得より前 → 削除側がその行を消す
//   - 行を作ったのがそれより後 → 印は既に付いているので、アップロード側が自分で消す
//
// auth-service は shared を使っていないので、キーの形（KeyPrefix）は auth-worker の accountDeletingKey と揃えること。
package accountdeletion

import (
	"context"

	"github.com/go-redis/redis/v8"
)

// KeyPrefix は印のキーの接頭辞。キーは "account_deleting:<ユーザー ID>"。
const KeyPrefix = "account_deleting:"

// Key はユーザー ID の印のキーを返す。
func Key(userID string) string { return KeyPrefix + userID }

// IsDeleting はユーザーのアカウントが削除中・削除済みかを返す。
// Redis に問い合わせられないときはエラーを返す（呼び出し側は安全側に倒して断る）。
func IsDeleting(ctx context.Context, rdb *redis.Client, userID string) (bool, error) {
	n, err := rdb.Exists(ctx, Key(userID)).Result()
	if err != nil {
		return false, err
	}
	return n > 0, nil
}
