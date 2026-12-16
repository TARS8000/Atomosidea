# aurora.json（aurora-edge・aurora-core の seccomp）

`aurora.json` は Aurora-Link のコンテナ（`aurora-edge`・`aurora-core`、試験の `fakesite`・`aurora-attack`）に掛ける
seccomp の**許可リスト**です。書いていないシステムコールは全部 `EPERM`（`defaultAction: SCMP_ACT_ERRNO`）。
`docker-compose.yml` の `security_opt: seccomp=./backend/aurora-link/seccomp/aurora.json` で読み込みます
（compose が中身を読んで Docker に渡すので、パスは compose のファイルからの相対）。

**`no-new-privileges:true` と必ず一緒に使います。** 外すと runc は権限を落とす前に seccomp を掛けるので、
`capget` などが断られて起動しません（`unable to get capability version from the kernel: operation not permitted`）。

## 許しているもの

| まとまり | システムコール | 引数の制限 |
|---|---|---|
| Go の実行時 | `futex` `nanosleep` `clock_nanosleep` `clock_gettime` `restart_syscall` `sched_yield` `sched_getaffinity` `getpid` `gettid` `tgkill` `get[e]uid` `get[e]gid` `rt_sigaction` `rt_sigprocmask` `rt_sigreturn` `sigaltstack` `munmap` `madvise` `getrandom` `uname` `epoll_create1` `epoll_ctl` `epoll_pwait` `eventfd2` `pipe2` `exit` `exit_group` `execve` | — |
| スレッド | `clone` | 名前空間のフラグ（`0x7E020000`）は不可（Docker の既定と同じ） |
| メモリ | `mmap` `mprotect` | `PROT_EXEC` は不可（実行できるメモリを作らせない） |
| 実行時の細部 | `arch_prctl` `prctl` `prlimit64` | `ARCH_SET_FS` だけ／`PR_SET_VMA`・`PR_SET_VMA_ANON_NAME` と `PR_SET_NO_NEW_PRIVS`（1）だけ／自分（pid 0）だけ |
| 自分を閉じ込める | `landlock_create_ruleset` `landlock_add_rule` `landlock_restrict_self` | — （`internal/sandbox`。起動の直後に実行・書き込みを絞る。絞るだけで広げることはできない） |
| 子を待つ | `wait4` | — （`selfcheck` が互換 ABI・Landlock の試しの子を待つ。子を作る `clone`・`execve` は前から許している） |
| ファイル | `openat` `openat2` `close` `read` `write` `pread64` `pwrite64` `lseek` `fstat` `fstatfs` `newfstatat` `statx` `fcntl` `fsync` `fdatasync` `ftruncate` `fchmod` `fchmodat` `renameat` `renameat2` `unlinkat` `mkdirat` `getdents64` `readlinkat` `getcwd` | — （書けるのは `/data` だけ。ルートは読み取り専用） |
| ネットワーク | `bind` `listen` `accept4` `connect` `getsockname` `getpeername` `setsockopt` `getsockopt` `sendto` `recvfrom` `sendmsg` `recvmsg` `sendmmsg` `recvmmsg` `writev` `shutdown` | — |
| ソケット | `socket` | `AF_INET`・`AF_INET6` で、プロトコルが 0・TCP・UDP のときだけ |

わざと別の errno を返しているもの（Go がそれを見て普通の方法に切り替える。Go 1.27.5 のソースで確かめた）：

| システムコール | 返す値 | 理由 |
|---|---|---|
| `clone3` | `ENOSYS` | Go のスレッドは `clone`。`clone3` はフラグがメモリにあって絞れない |
| `socket(..., IPPROTO_MPTCP)` | `EPROTONOSUPPORT` | Go は MPTCP が無いとみなして普通の TCP を使う |
| `splice` | `EINVAL` | `io.Copy`（TCP→TCP など）が read/write に切り替わる |
| `sendfile` `copy_file_range` | `ENOSYS` | 同上（ファイル→TCP、ファイル→ファイル） |

拒否するもの（一部）：`ptrace` `mount` `umount2` `unshare` `setns` `pivot_root` `chroot` `bpf` `perf_event_open`
`keyctl` `add_key` `request_key` `userfaultfd` `personality` `kexec_*` `*init_module` `delete_module`
`open_by_handle_at` `name_to_handle_at` `process_vm_readv/writev` `io_uring_*` `setuid` などの身元の変更・`capset`
`chown` の仲間・`mknod[at]` `memfd_create` `execveat` `ioctl` `seccomp` `pkey_*` `kill` `inotify_*` `pidfd_*`
`socket(AF_UNIX / AF_NETLINK / AF_PACKET / AF_ALG / AF_VSOCK)`。runc はリストより新しい番号のシステムコールには
`ENOSYS` を返す（これも拒否）。

アーキテクチャは `x86_64` と `aarch64` だけ（**サブアーキテクチャなし**。Docker の既定は `x86`・`x32`・`arm` も入れるが、入れない）。
64 ビットのプロセスも `int $0x80` で 32 ビットの互換 ABI を呼べる。互換 ABI を許すと、libseccomp は `socket` の決まりを
`socketcall(SYS_SOCKET)` に書き換え（`args[0]` の AF_INET だけ、が消え、`args[2]` の決まりは意味のないレジスターに掛かる）、
`mmap` は構造体へのポインターを取る `old_mmap` になる（`PROT_EXEC` の決まりが効かない）。実際に `int $0x80` で `AF_UNIX`・
`AF_NETLINK`・`AF_ALG`・`AF_VSOCK` のソケットと、実行できるメモリが作れた。サブアーキテクチャを入れなければ、互換 ABI の
システムコールは seccomp の「知らないアーキテクチャ」の扱いでスレッドごと殺される（`selfcheck` の `compat_abi` が確かめる）。
試したのは x86_64 だけ。aarch64 は同じ名前で通る想定（`arch_prctl` は aarch64 に無いので無視される）。

`PROT_EXEC` を断るだけでは「入れたコードを動かさせない」ことにはならない：`/proc/self/mem` を書き込みで開けば自分のコードを
書き換えられ、edge の `/data`（noexec にできない）に書いた ELF は `execve`（runc と docker exec のために許している）で動かせる。
この 2 つは seccomp では絞れない（`openat` のパスは見えない）ので、edge・core は起動の直後に Landlock で自分を閉じ込める
（実行はどこでも不可、書き込みは edge の `/data` の下だけ。`internal/sandbox`、`AURORA_LANDLOCK`）。

## 作り方（どう決めたか）

1. **試験用のプログラム**（`probe/main.go`。`//go:build ignore` なのでモジュールのビルドには入らない）で、
   Go 1.27.5 の静的バイナリが使う経路を一通り動かした：実行時（2000 の goroutine・タイマー・GC・
   スレッドの追加・非同期のプリエンプション）、シグナル、`/data` への書き込み（一時ファイル→`fsync`→`rename`、
   追記・`fdatasync`・`pread`/`pwrite`・`ftruncate`・`ReadDir`）、TCP・UDP（IPv4/IPv6）、HTTP、
   TLS 1.3 の mTLS（Ed25519 のピン留め）、DNS（Docker の内蔵 DNS）、CA 証明書の読み込み、
   `io.Copy` のゼロコピーの経路、wireguard-go（UDP の Bind）＋ gVisor netstack 2 台のトンネルの中の mTLS。
2. それを `strace -f` の下で、本番と同じ制限（uid 65532・読み取り専用・`cap_drop: ALL`・
   `no-new-privileges`・`--cpus 1`・256 MiB・pids 64、seccomp だけ unconfined）で動かして、出たシステムコールと
   引数（`clone` のフラグ、`mmap` の保護、`prctl`・`arch_prctl` の種類、`socket` の種類）を集めた。
3. 本物のバイナリ（`aurora-core`・`fakesite`・`aurora-attack` の `request`（複合 Bind・tcpbind）、
   2 台の `aurora-edge` を UDP と TCP でつないだ通し）も同じく strace で集め、和を取った。
   ここで `writev`（tcpbind の `net.Buffers`）が増えた。
4. runc（v1.3.5）が seccomp を掛けてから `execve` までに使う `fstatfs`・`openat2` を足した
   （足さないと `reopen exec fifo: ... fstatfs ...: operation not permitted` で起動しない）。
5. この `aurora.json` で、`probe selftest`・`probe deny`（上の拒否するものを全部呼んで、どれも断られること）、
   2 台の edge・core・偽の Atomosidea をつないだ通し（招待・一覧・サムネイル・再生リスト・セグメント・
   `docker exec` での `isolate`/`release`・ヘルスチェック・`docker stop` で終了コード 0）が通ることを確かめた。

注意：wireguard-go は Bind が `*conn.StdNetBind` そのもののときだけ `AF_NETLINK` で経路を見張る。
`internal/tunnel` は複合 Bind なので使わないが、`StdNetBind` をそのまま `device.NewDevice` に渡すと
`device.Up` が `operation not permitted` で失敗する（`PROBE_WG_BARE=1 probe selftest` で確かめられる）。
`net.Interfaces()` も `AF_NETLINK` を使うので使えない。

## 動いているコンテナで効いているかを見る

`docker exec <edge> /aurora-edge selfcheck`（core は `/aurora-core selfcheck`、試験の攻撃者は `/aurora-attack selfcheck`）は、
このリストだけが断る呼び出し（`AF_UNIX`・`AF_NETLINK`・`AF_PACKET` のソケット、`PROT_EXEC` の `mmap`）を試し、
どれも `operation not permitted` になることを確かめる（Docker の既定の seccomp ならこれらは通る）。
`int $0x80` の socketcall(AF_UNIX)・old_mmap(PROT_EXEC) は子のプロセスで試し（`compat_abi`。殺されれば `killed`）、
Landlock も子に掛けて確かめる（`sandbox`）。
あわせて uid・capability・`NoNewPrivs`・`Seccomp: 2`（自分と PID 1）・書ける場所・シェルの有無も見る。
通し試験（`test/e2e/run_e2e.py` の 10）が全部のコンテナで呼ぶ。

## 直すとき（Go・依存・runc を上げたとき）

Go や wireguard-go・gVisor を上げたら、次で確かめてからリストを直す（Git Bash。`MSYS_NO_PATHCONV=1` を付ける）。

```sh
cd backend/aurora-link
# 1) probe を作る（出力は seccomp/probe/probe。コミットしない。使い終わったら消す）
docker run --rm -v "$(pwd -W):/src" -w /src -e CGO_ENABLED=0 golang:1.27.5 \
  go build -trimpath -o seccomp/probe/probe ./seccomp/probe/main.go
# 2) 本番と同じ制限と aurora.json で動かす（edge のイメージに probe を差し込む。/data は名前付きボリューム）
docker build --target edge -t aurora-edge-check .
docker run --rm --entrypoint /p/probe -v "$(pwd -W)/seccomp/probe:/p:ro" -v aurora-probe-data:/data \
  --security-opt seccomp=seccomp/aurora.json --security-opt no-new-privileges \
  --cap-drop ALL --read-only --user 65532:65532 aurora-edge-check selftest   # deny も（0 allowed になること）
# 3) 断られたら、strace で何が要るかを見る（seccomp は外す。strace の入ったイメージを別に作る）
printf 'FROM alpine:3.24\nRUN apk add --no-cache strace && mkdir /data && chown 65532:65532 /data\n' \
  | docker build -t aurora-strace -
docker run --rm -v "$(pwd -W)/seccomp/probe:/p:ro" --security-opt seccomp=unconfined \
  --security-opt no-new-privileges --cap-drop ALL --read-only --user 65532:65532 \
  aurora-strace strace -f -qq -o /data/t /p/probe selftest   # /data は名前付きボリュームにして中身を読む
```

本物の edge・core でも同じように strace で集め（`docker cp` でバイナリを出して `aurora-strace` で動かす）、
`aurora.json` に無いものだけを足す。足すときは、Go のソースで本当に要るか（断られたら代わりの方法に
切り替わらないか）を確かめ、引数で絞れるものは絞る。
