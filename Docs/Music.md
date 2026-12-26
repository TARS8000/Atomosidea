# 音楽（アップロードとストリーミング再生）

音楽ファイルをアップロードし、検査（SFSP）→ HLS（音声だけ）への変換 → ストリーミング再生、までを行う機能。
作りは動画（video-upload-api / video-worker）と同じ流れだが、1 つのサービス `music-api` に受け付け・変換・参照・更新・削除をまとめている
（動画のように API が 2 つのサービスに分かれていないので、nginx の振り分けが簡単になる）。

この資料は「実装の契約」。名前・パス・列・環境変数を変えるときは、先にここを直してから関係するすべての場所を直す。

## 1. 流れ

```
ブラウザ → frontend(nginx) → music-api  POST /api/music/upload
                               ├─ app-db.music に status=scanning で記録
                               ├─ sfsp-api へ target_service=music（音声）
                               └─ ジャケット画像があれば sfsp-api へ target_service=music-cover
sfsp-worker（ClamAV / YARA）→ clean-files/<fileID>
   → Redis sfsp:completed:music        → music-api（変換 goroutine）
        ffprobe（音声があるか・長さ・ビットレート・タグ）→ ffmpeg で AAC の HLS（64k / 128k / 256k）
        埋め込みのジャケット画像があれば JPEG にして保存 → MinIO music/<id>/... → status=public
   → Redis sfsp:completed:music-cover  → music-api（ジャケット goroutine）
        画像を ffmpeg で JPEG（最大 512x512）に作り直して保存 → cover_path を更新
再生：ブラウザ（hls.js / Safari はネイティブ）→ /api/music/<id>/stream/playlist.m3u8 → nginx → MinIO music/<id>/stream/playlist.m3u8
```

## 2. サービス

| 項目 | 値 |
|---|---|
| ディレクトリ | `backend/music-service/music-api`（Go モジュール名 `music-api`、`replace github.com/atmosidea/shared => ../../shared`） |
| コンテナ名 | `atmosidea-music-api`（compose のサービス名 `music-api`） |
| ポート | `8086`（nginx の upstream 名 `music_api`） |
| イメージ | video-upload-api と同じ形（ルートコンテキストで `COPY . .` → `WORKDIR /app/backend/music-service/music-api`、最終段は alpine + `ffmpeg>=8.1.4-r0`） |
| 作業ディレクトリ | `UPLOAD_DIR=/storage/music`（ホストの `./backend/music-service/upload_workdir:/storage`。git には入れない） |
| ネットワーク | `atmosidea-network`・`backend-db-network`・`sfsp-isolated-net`（video-upload-api と同じ） |

## 3. 環境変数（music-api が読むもの）

| 変数 | 既定 | 説明 |
|---|---|---|
| `DATABASE_URL` | 必須 | app-db（`POSTGRES_USER` で接続。ほかのアップロード API と同じ） |
| `JWT_SECRET` | 必須 | |
| `UPLOAD_DIR` | 必須 | 変換の作業ディレクトリの親 |
| `MUSIC_MINIO_ENDPOINT` / `MUSIC_MINIO_ACCESS_KEY_ID` / `MUSIC_MINIO_SECRET_ACCESS_KEY` / `MUSIC_MINIO_USE_SSL` | 必須（SSL は false） | `music` バケットの読み書き |
| `SFSP_CLEAN_MINIO_ENDPOINT` / `SFSP_CLEAN_MINIO_ACCESS_KEY_ID` / `SFSP_CLEAN_MINIO_SECRET_ACCESS_KEY` / `SFSP_CLEAN_MINIO_USE_SSL` | 必須 | clean-files の読み取り（compose では `SFSP_MUSIC_WORKER_ACCESS_KEY` / `SFSP_MUSIC_WORKER_SECRET_KEY` を渡す。GetObject だけ） |
| `SFSP_CLEAN_BUCKET_NAME` | `clean-files` | |
| `SFSP_API_URL` / `SFSP_API_KEY` | 必須 | `x-sfsp-client-env` |
| `REDIS_ADDR` / `REDIS_PASSWORD` / `REDIS_DB` | 必須 | `x-redis-env`（shared/config） |
| `TEAM_SERVICE_URL` | `http://team-service:8080` | |
| `MAX_MUSIC_UPLOAD_BYTES` | `524288000`（500 MiB） | 音声ファイル本体の上限 |
| `MAX_IMAGE_UPLOAD_BYTES` | `10485760`（10 MiB） | ジャケット画像の上限 |
| `MUSIC_FFMPEG_MAX_CONCURRENCY` | `2` | 同時に動かす変換の数 |
| `MUSIC_FFMPEG_TIMEOUT` | `1h` | ffmpeg 1 回の上限 |
| `CHUNK_UPLOAD_DIR` | `/tmp/chunked-uploads/music` | 分割アップロードの置き場所 |
| `x-upload-limit-env` の各変数 | | 本数・保存量・ディスクの空き（shared/ratelimit・uploadguard） |

`.env` に足す秘密値（secret-check が確かめる。空・短い・見本のままなら起動しない）：
`MUSIC_MINIO_ACCESS_KEY_ID`・`MUSIC_MINIO_SECRET_ACCESS_KEY`・`SFSP_MUSIC_WORKER_ACCESS_KEY`・`SFSP_MUSIC_WORKER_SECRET_KEY`。
auth-service もアカウント削除のために `MUSIC_MINIO_ACCESS_KEY_ID` / `MUSIC_MINIO_SECRET_ACCESS_KEY` を読む（エンドポイントは `MUSIC_MINIO_ENDPOINT`、無ければ `MINIO_ENDPOINT`）。

## 4. DB（app-db の `public.music`）

```sql
CREATE TABLE IF NOT EXISTS public.music (
    id VARCHAR(10) PRIMARY KEY,                -- crypto/rand 5 バイトの 16 進 10 文字
    uploader_id UUID NOT NULL,
    title VARCHAR(255) NOT NULL,
    artist VARCHAR(255),                       -- 空ならファイルのタグ（artist）から埋める
    description TEXT,
    filename VARCHAR(255) NOT NULL,            -- 元のファイル名（表示用。ローカルのパスには使わない）
    playlist_path VARCHAR(255),                -- public になったら /api/music/<id>/stream/playlist.m3u8
    cover_path VARCHAR(255),                   -- /api/music/<id>/cover/<16 桁の 16 進>.jpg（無ければ NULL）
    duration_seconds DOUBLE PRECISION,         -- 曲の長さ（秒）。分からなければ NULL
    status VARCHAR(50) NOT NULL DEFAULT 'scanning',
    sfsp_job_id UUID,                          -- 音声のスキャンジョブ
    cover_sfsp_job_id UUID,                    -- スキャン中のジャケット画像のジョブ（終われば NULL）
    processing_details TEXT,
    team_id VARCHAR(24),                       -- NULL なら全体公開、チームトークンならそのチーム限定
    upload_bytes BIGINT NOT NULL DEFAULT 0,    -- 保存量の上限（shared/uploadguard）に使う
    created_at TIMESTAMP WITH TIME ZONE DEFAULT CURRENT_TIMESTAMP NOT NULL,
    updated_at TIMESTAMP WITH TIME ZONE DEFAULT CURRENT_TIMESTAMP NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_music_sfsp_job_id ON public.music(sfsp_job_id);
CREATE INDEX IF NOT EXISTS idx_music_cover_sfsp_job_id ON public.music(cover_sfsp_job_id);
CREATE INDEX IF NOT EXISTS idx_music_uploader_id ON public.music(uploader_id);
-- updated_at のトリガー（trg_music_updated_at）と、sfsp_worker への SELECT の付与
```

- 新しい DB は `backend/datebase/app-db/init.sql` が作る。既存の DB は music-api が起動時に同じ定義で作る（`CREATE TABLE IF NOT EXISTS`、`sfsp_worker` ロールがあれば `GRANT SELECT`）。
- status：`scanning` → `processing` → `public`。失敗は `error`（変換の失敗・音声が無い）、`quarantined`（malicious / suspicious）、SFSP の結果そのまま（`failed` / `invalid` など）。`scanning` と `processing` 以外は終端。
- 公開範囲は動画と同じ：投稿者・管理者以外には `status='public'` だけ。`team_id` があればチームの `can_view` も要る（見せられなければ 404）。

## 5. SFSP・Redis

| 用途 | target_service | 完了キュー（`backend/shared/queue`） |
|---|---|---|
| 音声 | `music` | `sfsp:completed:music`（`queue.MusicCompletionQueue`） |
| ジャケット画像 | `music-cover` | `sfsp:completed:music-cover`（`queue.MusicCoverCompletionQueue`） |

- sfsp-api の `allowedServices` に 2 つを足す。sfsp-worker の後片付け（`cleanupTableQuery`）は
  `music` → `SELECT status FROM public.music WHERE sfsp_job_id = $1`、
  `music-cover` → `SELECT 'processing' FROM public.music WHERE cover_sfsp_job_id = $1`
  （行が見つかる＝まだ取り込んでいない。公開済みの曲のジャケット差し替えで、曲の `public` を見て取り込む前に消さないため）。
- 完了イベントは `DequeueReliable` で取り出し、DB を終端状態にしてから `Ack` する。起動時に `RecoverProcessing`。
- clean-files のキーは SFSP のファイル ID（`ev.FileID.String()`）。
- 保存量：`uploadguard.SchemaSQL` に `ALTER TABLE IF EXISTS public.music ADD COLUMN IF NOT EXISTS upload_bytes ...`、`UsageSQL` に `music.uploader_id` の合計を足す。
- 本数の制限（`ratelimit.CheckUpload`）はゲーム・静的サイト・動画と同じ Redis のキーで合計して数える。
- 変換待ちの数（`UPLOAD_MAX_TRANSCODE_BACKLOG`）は動画だけを数える。音楽は軽いので、`CheckServer` は `transcode=false` で呼び、同時数は `MUSIC_FFMPEG_MAX_CONCURRENCY` で抑える。

## 6. 受け付ける音声と変換

- 受け付けの判定はファイルの先頭のバイト（申告の Content-Type や拡張子は信じない）：
  `ID3`（MP3）・MPEG のフレーム同期（`0xFF` と次のバイトの上位 3 ビットが立つ。MP3 / AAC ADTS）・`fLaC`・`OggS`（Vorbis / Opus）・
  `RIFF....WAVE`・`FORM....AIFF` / `AIFC`・4 バイト目からの `ftyp`（M4A / MP4）・`1A 45 DF A3`（WebM / Matroska）。それ以外は 415。
- 変換の前に ffprobe で音声のストリームがあるかを確かめる。無ければ `error`（「音声が見つかりません」）。
- HLS：AAC-LC・ステレオ・44.1 kHz、`64k` / `128k` / `256k`。いちばん低い 64k は必ず作り、それより上は元のビットレート × 1.05 以下のものだけ
  （元が分からなければ全部）。セグメントは 6 秒の MPEG-TS（`-hls_time 6 -hls_playlist_type vod`）。`-map 0:a:0 -vn -map_metadata -1`。
  1 回の ffmpeg で全部の音質を出す。マスタープレイリストは `#EXT-X-STREAM-INF:BANDWIDTH=<bps>,CODECS="mp4a.40.2"`。
- ジャケット画像：
  - アップロード時のフォーム `thumbnail`、または更新（PUT）のフォーム `cover`（どちらの名前でも受ける）。JPEG / PNG / GIF / WebP だけ（先頭のバイトで判定）、`MAX_IMAGE_UPLOAD_BYTES` まで。SFSP（`music-cover`）を通す。
  - 取り込むときは ffmpeg で JPEG に作り直す（`scale=w='min(512,iw)':h='min(512,ih)':force_original_aspect_ratio=decrease`、元より大きくはしない・1 枚）。元の画像のバイト列をそのまま配信しない。
  - 音声ファイルに埋め込みの画像（attached_pic）があり、ジャケットがまだ無く・スキャン中でもなければ、変換のときに取り出して使う
    （`UPDATE ... WHERE cover_path IS NULL AND cover_sfsp_job_id IS NULL`。0 行なら上げた画像を消す）。
  - 差し替えたら古い画像（`<id>/cover/` の下のもの）を消す。

## 7. MinIO

- バケット `music`（`mc anonymous set download`。nginx が読み取りだけ中継する）。
- ポリシー `app-music-policy`（`music` バケットに `s3:*`）→ ユーザー `MUSIC_MINIO_ACCESS_KEY_ID`。
- ポリシー `sfsp-music-worker-policy`（`clean-files/*` の `s3:GetObject` だけ）→ ユーザー `SFSP_MUSIC_WORKER_ACCESS_KEY`。
- オブジェクトの置き方（ID ごとに 1 つの接頭辞にまとめ、削除は `<id>/` の下を全部消すだけにする）：

| キー | 中身 | Content-Type |
|---|---|---|
| `<id>/stream/playlist.m3u8` | マスタープレイリスト | `application/vnd.apple.mpegurl` |
| `<id>/stream/<64k\|128k\|256k>/playlist.m3u8` | 音質ごとのプレイリスト | 同上 |
| `<id>/stream/<64k\|128k\|256k>/segment%03d.ts` | セグメント | `video/mp2t` |
| `<id>/cover/<16 桁の 16 進>.jpg` | ジャケット画像（名前は毎回ランダム） | `image/jpeg` |

## 8. API（music-api。すべて JSON）

| メソッド・パス | 認証 | 説明 |
|---|---|---|
| `POST /api/music/upload` | 必須 | multipart：`audio`（ファイル）か `upload_id`（分割アップロード）、`title`（必須・255 文字まで）、`artist`（255 文字まで）、`description`（5000 文字まで）、`team_id`（任意・投稿権限 `can_post` を確かめる）、`thumbnail`（任意のジャケット画像）。→ `202 {"message","musicId","status"}`。400 / 401 / 403 / 413 / 415 / 429 / 503 |
| `POST /api/music/upload/chunks`、`PUT /api/music/upload/chunks/:id/:index` | 必須 | 分割アップロード（shared/chunkupload、kind は `music`） |
| `GET /api/music?q=&team=` | 任意 | 公開済みの一覧（新しい順に 50 件）。`q` はタイトルかアーティストの部分一致。`team` があれば `can_view` を確かめてそのチームのもの、無ければ `team_id IS NULL` のもの |
| `GET /api/music/:id` | 任意 | 詳細。投稿者・管理者は状態にかかわらず見られ、`processing_details` も返る。`scanning`・`processing` のときは投稿者・管理者に `progress`（下）も返る。ほかの人には 404 で隠す |
| `PUT /api/music/:id` | 必須（投稿者・管理者） | multipart か urlencoded：`title`（必須）・`artist`・`description`・`cover`（任意）。画像なしは 200、画像ありは 202 `{"message","job_id","status":"scanning"}` |
| `DELETE /api/music/:id` | 必須（投稿者・管理者） | 行を消し（失敗したら何もせず 500）、変換中ならそれを止めてから MinIO の `<id>/` の下を消す |
| `DELETE /api/music/:id/cover` | 必須（投稿者・管理者） | ジャケット画像を消して `cover_path` を NULL に |

- 認証はほかのサービスと同じ（JWT は HS256 固定・`jti` 必須・Redis の `blocklist:<jti>` を確かめ、Redis に届かなければ拒否）。
- アップロードは行を作った直後に `shared/accountdeletion` の印を確かめ、削除中のアカウントなら作った行を消して断る。
- 画像つきの `PUT` は `imageLimitMiddleware`（`IMAGE_UPLOAD_LIMIT_PER_HOUR`、ほかの画像の差し替えと合計）で数える。

一覧・詳細の 1 件（`Music`）：

```json
{
  "id": "0123456789", "title": "曲名", "artist": "アーティスト", "description": "",
  "uploader_id": "<UUID>", "team_id": "", "status": "public", "processing_details": "",
  "playlist_path": "/api/music/0123456789/stream/playlist.m3u8",
  "cover_path": "/api/music/0123456789/cover/0123456789abcdef.jpg",
  "duration_seconds": 215.3, "cover_scanning": false, "created_at": "2026-12-18T00:00:00Z"
}
```

文字列の項目は無ければ `""`、`duration_seconds` は分からなければ `0`、`cover_scanning` は `cover_sfsp_job_id` が入っているか。

進み具合（`progress`、詳細だけ）：`backend/shared/progress` の形（`stage`・`label`・`percent`・`eta_seconds`・`done`・`total`・`updated_at`。分からない項目は省く）。
変換する goroutine（`processMusicAsync`）が Redis の `progress:music:<id>` に書き、終わったら消す。
詳細 API は `scanning`・`processing` のときだけ投稿者・管理者に返す（Redis に読めなければ 1 秒で諦めて省く。API は失敗させない）。
`scanning` で Redis に無ければ `{"stage":"scanning","label":"セキュリティスキャン中"}` を組み立てて返す。

| stage | label | % |
|---|---|---|
| `queued` | 変換の順番待ち | なし |
| `downloading` | 音声ファイルを取り出し中 | バイト数 |
| `converting` | 音声を変換中 | ffmpeg の `-progress` の変換済みの時間 ÷ 曲の長さ（長さが分からなければなし） |
| `uploading` | 配信用のファイルを保存中 | バイト数 |
| `cover` | ジャケット画像を取り出し中 | なし（埋め込みのジャケットを取り出すときだけ） |

マイページ（mypage-service）：`GET /api/my/music` → `[{"id","title","artist","thumbnail_url"(=cover_path),"status","uploader_id","created_at"}]`。
`public.music` がまだ無い DB では `[]` を返す。

## 9. nginx（frontend/nginx.conf）

- `upstream music_api { server music-api:8086; }`、`upstream music_storage { server minio:9000; }`。compose の frontend は music-api の起動を待つ（upstream のホスト名を起動時に引くため）。
- `location ~ ^/api/music/upload/chunks(/|$)`：動画の分割アップロードと同じ（51m・req_chunk）。
- `location /api/music/upload`：動画のアップロードと同じ制限、`client_max_body_size 550m`。
- `location ~ '^/api/music/([a-z0-9]{10})/((?:stream|cover)/.+)$'`：`rewrite ... /music/$1/$2 break;` で MinIO へ。`limit_except GET HEAD { deny all; }`、
  キャッシュ（キー `"m|$uri"`・200 は 10 分）、`sandbox` の CSP と `nosniff`、`Cache-Control: public, max-age=3600`（ジャケットは名前が毎回変わるので長く覚えてよい）。
- `location /api/music`：music-api へ（`req_api`）。
- OGP 用の口（8081）：`location ~ '^/api/music/[a-z0-9]{10}$'`（GET・HEAD だけ、Authorization と Cookie を消す）。
- 末尾スラッシュなしの `proxy_pass`（Trap 1）。

## 10. 画面

| URL | 画面 |
|---|---|
| `/upload?type=music` | 統合アップロード画面の「音楽」（`audio/*` と拡張子、アーティスト欄、ジャケット画像）。応答の ID は `musicId` |
| `/music/:id` | 音楽の詳細・プレイヤー（hls.js。iPhone はネイティブ）。処理中は 3 秒ごとに状態を読み直し、投稿者・管理者には進み具合（`ProcessingProgress`）を出す。再生は下の「プレイヤー」 |
| `/edit-music/:id` | 曲名・アーティスト・説明・ジャケットの変更 |

- トップページ・マイページのタブの最後に「音楽」を足す（トップの Aurora-Link の欄はタブ番号 0〜3 を見ているので、音楽のタブ 4 では何も出ない）。
- チームの詳細ページにも音楽の一覧を出す（`GET /api/music?team=<トークン>`）。
- OGP：`/music/<id>` は `GET /api/music/<id>` から（`og:type` は `music.song`、画像は `cover_path`）。

### プレイヤー（ページを移っても止めない）

- `<audio>` と hls.js はページの中でなく、`App.tsx` の `MusicPlayerProvider`（`src/context/MusicPlayerContext.tsx`）に 1 つだけ置く。SPA の中でページを移っても曲は止まらない。
- 詳細ページの再生ボタンで、その曲をプレイヤーに入れる。iPhone で鳴らすため、音源は押した処理の中でつなぐ。
- ほかの曲を再生中に詳細ページを開いても、再生ボタンを押すまでは止めない。
- 曲が入っているあいだは、画面の下に再生バー（`src/components/MusicMiniPlayer.tsx`）を出す。中身はジャケット、曲名、再生・一時停止、× です。
  - × で止めてバーを消す。
  - 曲名を押すと詳細ページへ移る。
  - その曲の詳細ページでは、バーは出さない。
- ロック画面・通知の表示と操作（Media Session）もプロバイダーが受け持つ。
- 曲名やジャケットが変わったら、詳細ページを開いたときに `updateTrack` で反映する。
- ほかの `<video>`・`<audio>`（動画のページなど）が鳴り始めたら、音楽は一時停止する。
- 再生中の曲を消したら止める。
- 止まる場面：
  - ページを読み直す・閉じる
  - Aurora-Link のほかの鯖のアプリのページへ移る（文書を読み直すため）
  - Google ログインへ移る

## 11. アカウント削除

auth-service は、ゲーム・静的サイト・動画と同じく「行を先に消す → ファイル」の順で、`DELETE FROM music WHERE uploader_id = $1 RETURNING id` の各 ID について
MinIO `music` の `<id>/` の下を消す。`public.music` がまだ無い DB（`to_regclass('public.music') IS NULL`）では何もしない。
変換中の曲は、music-api が行の消えたことに気づいて変換を止め、上げたファイルを片付ける。

## 12. 知っておくこと

- 配信（`/api/music/<id>/stream/...`・`/cover/...`）は動画と同じく ID を知っていれば誰でも読める（チーム限定の曲も）。一覧・詳細 API は権限を確かめる。
- 既存の環境に入れるときは、`.env` に 3 章の 4 つの秘密値を足してから `docker compose up -d --build`（minio-init がバケット・ユーザー・ポリシーを作り、music-api がテーブルを作る）。
