# 運用手順書: リリース（オーナー）

statecairn の版を出す手順。**イメージもバイナリも配布しない**（legal/image-licenses.md §1）。版はタグとソースだけで、利用者はタグのコミットから `deploy/release/build.sh` で各自ビルドする（kubernetes.md §5、k3s.md §4）。


## 前提

- リポジトリの設定:
  - タグのルールセット（`vN`）: タグを作り、動かし、消せるのはオーナー（Repository admin）だけ。利用者がビルドするタグのコミットを、後から差し替えられないようにする。
  - Immutable releases が有効: 公開したリリースのノートとタグは変えられない。
- 手元に必要なもの: git、gh（push できる権限でログイン済み）。
- 版の番号は v0.3.0 から始める（v0.2.0 以前の番号は使わない）。

## 手順

1. main を最新にし、main の CI が通っていることを確かめる。
2. タグを作って push する。`--tags` は使わない。

   ```sh
   git switch main && git pull
   git tag -a v0.3.0 -m v0.3.0
   git push origin v0.3.0
   ```

3. リリースのノートを書いて公開する。添付ファイルは付けない。ノートには、利用者に要る作業（新しいマイグレーション、設定の追加や変更、手順書の変更）を書く。

   ```sh
   gh release create v0.3.0 --verify-tag --title v0.3.0 --notes-file notes.md
   ```

4. 手元で、タグのコミットからイメージをビルドできることを確かめる（利用者と同じ手順。kubernetes.md §5）。Dockerfile の固定した版の Alpine のパッケージがリポジトリから消えていると失敗する。そのときは版を上げる PR を出し、新しいタグで出し直す。
