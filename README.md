# Mnemosyne の稼働状況とバックアップ

[公開ページ](https://mnemosyne.moukaeritai.work/) は、MCP サーバーの応答、直近のバックアップ処理、次回予定、保存量を表示します。UTC と日本時間を切り替えられます。履歴の集計日は UTC に固定しています。

この独立ブランチはページと PWA、公開用の集計処理を管理します。関連するソースは同じリポジトリの [Python 本体](https://github.com/TakashiSasaki/mnemosyne/tree/fix/v4.0.0-kg-extraction-transactions)、[Go ブリッジ](https://github.com/TakashiSasaki/mnemosyne/tree/mcp-bridge)、[OpenAI 互換プロキシ](https://github.com/TakashiSasaki/mnemosyne/tree/mcp-bridge-openai-compat-proxy) で確認できます。

## データの扱い

Caddy が public/ 内の指定した静的ファイルを提供します。ステータスは同一オリジンの /status.json にアクセスしたときだけ、systemd のプライベートな Unix ソケットを通して集計します。集計処理は Python 3.11 以上の標準ライブラリを使用します。

- ブリッジのローカルヘルスチェックから、応答と準備状態を判定します。MCP ツールの呼び出しは行いません。
- ユーザー用の mnemosyne-snapshot.service とタイマーの情報、日次保存処理が発行した mnemosyne-daily-v1 形式の検証済み世代を読みます。現在の保存方針は本文7日分と、検索用ベクトル・SQLite 一式の各最新1回分です。
- 復元検証は日次バックアップ処理が公開前に実施します。公開用の処理は保存物のサイズと SHA-256 を照合し、検査済みの世代への切り替え時刻を最終成功日時として表示します。経過時間や前回のタイマー起動日時から更新の遅れも検出します。
- 公開内容は状態、日時、圧縮容量に限定しています。バックアップ、DB、鍵、ログ、内部パス、ヘルスチェックの生の応答は公開しません。画面を開いている間は毎分再取得し、サーバー側の集計結果は最長10秒間再利用します。
- インストールにはブラウザが提供する操作を使用します。非対応の環境では端末別の手順を案内します。Service Worker は公開用の画面とアイコンだけを保存します。オフラインでは最新値を表示しません。

## インストール表示

アプリとして起動したとき、ブラウザからインストールの通知を受けたとき、対応するブラウザでこの PWA を検出したときに「インストール済み」と表示します。通常のタブでも初回表示時、タブに戻ったとき、手動・自動更新時に再確認します。インストール操作への同意だけでは完了と判定しません。

通常のタブでは [getInstalledRelatedApps](https://developer.chrome.com/docs/capabilities/get-installed-related-apps) による確認に対応していないブラウザもあります。判定できない場合はインストールの案内を残します。インストール状態の保存やサーバーへの送信は行いません。別のドメインに配備する場合は、マニフェストの related_applications 内の id を配備先の PWA の絶対 URL に合わせてください。

## 配備

想定環境は、日次バックアップと Caddy を同じ systemd ユーザーで運用する Linux ホストです。site ブランチのクリーンな作業ツリーから次を実行します。

```sh
python3 -IB -m unittest discover -s tests
node --check public/app.js
node --check public/sw.js
./deploy/install.sh
```

配備処理はコミット済みの内容をユーザーのホームへ展開し、公開ファイルのキャッシュ名に Git リビジョンを埋め込みます。ソケットだけを有効化します。集計サービスは要求を受けると起動します。既存のバックアップ処理やタイマーの設定は変更しません。

初回はホスト側の Caddy サイト定義に、既存の監視用ハンドラーの直後、既定の拒否処理の直前で `import {$HOME}/.local/share/mnemosyne-site/site.caddy` を読み込ませます。Caddy の実行環境で HOME と XDG_RUNTIME_DIR を設定し、ホスト共通の access_notice_upstream スニペットを用意してください。既存の MCP、監視、エラー処理が維持されていることを確認してから、検証済みの設定をリロードします。サイトの実行時に Git 作業ツリーは不要です。

## ブラウザ検査とアイコン

Playwright と Chromium を用意した開発環境で実行します。標準の Chromium パスを使わない場合は両方のコマンドに `--chromium /path/to/chrome` を追加できます。ブラウザ検査は通常の稼働状態で実行してください。新しい一時プロファイルを使用し、OS へのインストールは行いません。

```sh
python3 -IB tests/browser.py https://mnemosyne.moukaeritai.work
python3 -IB tools/render-icons.py
```

アイコンの原画は public/favicon.svg です。生成対象は複数サイズの ICO、Apple Touch Icon、通常用とマスク対応の 192px・512px PNG です。

Copyright (c) 2026 佐々木隆志 (Takashi Sasaki) <takashi316@gmail.com> (https://x.com/TakashiSasaki)
