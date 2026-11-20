# mnemosyne-mcp

Hermes プラグインとして管理されている `mnemosyne` (`mnemosyne-memory`) の `site-packages` を直接編集せず、また上流リポジトリをフォークせずに、運用上必要なパッチをランタイムで適用する薄いラッパーリポジトリです。

## 構成

- `run.sh`: `~/.hermes/hermes-agent` の `pm.environments.selected_venv()` からアクティブな Hermes 仮想環境の Python を動的に検出し、`server.py` を起動します。プラグイン更新により venv のハッシュが変わっても追従します。
- `server.py`: 起動時に以下のパッチを適用した上で `mnemosyne.mcp_server.main()` を実行します。
  1. `mnemosyne.mcp_server._build_mcp_server` をラップし、`Server.version` が空の場合に SemVer 2.0.0 準拠のバージョン（`<mnemosyne.__version__>+local.<short-sha>[.dirty]`）を設定します。
  2. `uvicorn.Config.__init__` をラップし、`server_header` が未指定の場合のデフォルトを `False` にして `Server: uvicorn` ヘッダの送出を抑止します。
- `version.py`: `mnemosyne.__version__` と本リポジトリの Git コミットハッシュからバージョン文字列を生成します。
- `tests/test_wrapper.py`: パッチ挙動およびバージョン表記の単体テスト。

## 動作確認・テスト

```bash
# ユニットテスト
/data/mnemosyne-mcp/main/run.sh --help
```

```bash
# unittest の実行（Hermes venv Python を使用）
$(/home/ubuntu/.hermes/tools/python-3.14.9+20261021-linux-arm64/bin/python3 -c "import sys; from pathlib import Path; p=Path.home()/'.hermes/hermes-agent'; sys.path.insert(0, str(p)); import pm.environments as pe; print(pe.venv_python(pe.selected_venv(p)))") -m unittest discover -s /data/mnemosyne-mcp/main/tests -v
```
