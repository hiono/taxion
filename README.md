# Taxion

Taxion は、人間の曖昧な思考を対話によって整理し、実行可能な計画へ昇華し、複数の Agent / Role の協調とガードレールによって、人間が意図した成果物と Job の完遂を支援するソフトウェアです。

Taxion は、最初から完全な要求仕様や実装手順を利用者へ要求しません。断片的な考え、希望、疑問、違和感、未整理の制約を対話の出発点として扱います。目的・制約・受入条件を明確にし、計画、実行、質問、回答、レビュー、修正、中断、再開を同じ Job の文脈へ結び付けます。

## 製品が実現すること

- 曖昧な依頼から目的、制約、受入条件を整理する。
- 新しい情報や成果に応じて計画を見直す。
- 複数の Agent / Role が調査、計画、実装、レビュー、修正を協調する。
- 情報不足を質問、回答、明示した仮定、部分作業によって解消する。
- 人間が判断・承認・介入する境界を保持する。
- Job の目的、判断、実行状態、成果、証拠を永続化し、同じ Job を安全に再開する。
- 実行状態や成果の出所が不明な場合に、成功を推測せず安全に停止・照合する。

## 設計の基本原則

1. 製品目的と利用者価値を最上位の評価基準とする。
2. 旧設計の制約を温存せず、新しいドメイン不変条件から再構築する。
3. Job の同一性、承認、対象・資源境界、禁止副作用、認証・認可、データ整合性を強制する。
4. 会話、提案、Role の判断だけで実行権限を拡張しない。
5. ドメイン不変条件は生成・変更・保存・復元・外部入力の全経路で強制する。
6. Taxion内部6 Actor通信はJobMessage、外部Agent相互運用はA2Aとし、両者を混同しない。
7. Observation、Conformance、Admission、Execution Permissionを分離し、観測や受入れから実行権限を推論しない。
8. 合成テスト、SDK互換性、実Provider実行、実Job完遂の証拠を混同しない。

## 現在利用できる機能

- `taxion provider login`：通常のCopilot CLIプロファイルへログインします。単体CLIで認証済みなら再ログインは不要です。
- `taxion run --request "..." --allow-coder-tools --working-directory <path>`：Linux/Windows上でPlanner、Coder、Reviewerを順に実行し、レビュー後にCoderへ修正を依頼して再レビューします。Copilot CLIとGit、Linuxでは`diff`も必要です。Windowsの差分はGitで比較します。PlannerとReviewerは編集用ツールを使用せず、Plannerは必要時に利用者へフォームで質問します。Coderのホスト実行は明示指定が必要です。ProviderとCoderはOS隔離されず、Coderは指定ディレクトリ外やネットワークにもアクセスできます。
- ローカル実行はOIDC認証や操作ごとの許可を要求せず、会話をローカルJobに保存します。Trusted Jobの承認・完了、自動復旧、対象の固定、実行中の排他を提供するものではありません。失敗時の変更と保存済みの会話は残り、終了後の子プロセス停止は保証されません。
- `taxion auth login`：OIDC Authorization Code Flow with PKCEでHUMAN Principalを検証します。ログインSessionやtokenは保存しません。
- `taxion job create --request "..."`：OIDC認証後、原文依頼とIntakeProvenanceを同一Job transactionで保存したDRAFT Jobを作成します。
- `taxion job authorize-planning ... <job-id>`：OIDC再認証後、DRAFT Jobに束縛したbounded read-only PlanningAuthorizationを発行・永続化します。
- `taxion job start-planning --authorization-id <grant-id> <job-id>`：OIDC再認証後、grantを再検証し、Taskless PLANNER RoleExecutionとProvider Start intentを永続化します。Providerは起動しません。
- `taxion job message --body "..." <job-id>`：OIDC再認証後、Jobの所有者からControllerへの補足を保存します。`--to <role-execution-id>` で宛先、`--reply-to <message-id>` で返信先を指定できます。保存のみで、Agentへの自動配送は行いません。
- `taxion dev job create --request "..."`：開発・永続化テスト専用の未認証ローカルDRAFT Jobを作成します。
- `taxion dev provider login`：通常のCopilot CLIプロファイルへログインします。
- `taxion dev provider run --prompt "..."`：Copilot CLIをACP stdioで起動し、自然言語promptを1回送信して応答を表示します。ツール権限要求はすべて拒否します。ACP AdapterはTask実行を受け付けません。これはProvider接続のスモークテストであり、承認済みJobのCoder実行ではありません。
- `taxion dev provider run --provider opencode --prompt "..."`：OpenCodeの既存プロファイルとモデル設定を使うスモークテストです。Jobには接続されません。
- `taxion dev provider run --provider opencode --job <local-job-id>`：未認証のローカルDRAFT Jobに限り、依頼と過去の会話を自然言語でProviderへ渡し、Controller / Orchestrator間の記録として同じJobへ保存します。`--prompt`を省略するとJobの依頼を使います。各実行は新しいSessionを開始し、履歴のコピーで文脈を再構成します。Provider失敗時も送信前に保存した入力は残ります。取得した応答は保存してからProviderを終了します。認可済みJob実行やAgent間自動配送ではありません。
- 上記に `--consult` を付けると、主Agentの質問を別Sessionへ渡し、その回答を同じ主Agent Sessionへ戻します。質問・回答はOrchestratorによる記録として返信関係をつけて順に保存し、失敗時も保存済みの内容は残ります。質問を必ず一回求める開発用の実験であり、RoleExecution間の配送や終了後のSession再開ではありません。
- 上記に `--review` を付けると、Plannerの計画をCoderへ、CoderのテキストをReviewerへ渡し、指摘を同じCoder Sessionへ戻した後、必要な文脈を新しいReviewer Sessionへ渡して再レビューします。`--consult` も付けると、Coderに質問を一つ求め、同じPlanner Sessionの回答を同じCoder Sessionへ戻してから作業を続けます。各応答はOrchestratorの記録として順に保存します。既定ではツール権限要求を拒否します。
- `--review --allow-coder-tools` はCoderのツール権限要求を許可し、作業ディレクトリのファイルを直接編集できるようにします。**OS隔離はなく、Coderはディレクトリ外やネットワークにもアクセスできます。** 失敗時も変更は残り、終了後の子プロセス停止は保証されません。PlannerとReviewerのツール権限要求は引き続き拒否しますが、Provider自体もOSで隔離されていません。正式なJob実行ではありません。
- Gitリポジトリでは、Planner完了後、Coder開始前に取得した作業ファイルとindexを基準とする差分をReviewerのProviderへ送ります。基準取得時点ですでに存在する変更は含まれず、別途確認が必要です。既存の未追跡ファイルへの変更も含みます。無視された未追跡ファイル、作業ディレクトリ外、バイナリとsubmoduleの内容は含みません。変更・削除された行や別名にコピーされた内容は送信されるため、秘密情報を含む作業領域には注意してください。作業領域は取得中・取得後にも変更されうるため、差分は完全な独立検証を保証しません。Gitリポジトリでない場合など、Gitの確認ができない場合は警告してテキストのみをレビューします。未解決の競合、8 MiBを超える変更ファイルや差分などの取得エラーでは終了し、変更は残ります。比較用の一時ファイルは所有者のみが読めるディレクトリに置いて削除しますが、強制終了時には残ることがあります。
- `taxion job show <job-id>`：Jobの現在の内容をJSONで表示します。
- `taxion job list`：保存済みJobを一覧表示します。

ローカルJobで計画・レビューを一巡させる例（`JOB_ID` は作成時に表示されたIDに置き換えます）：

```sh
taxion dev job create --request "小さなCLIツールの案を作る"
taxion dev provider run --provider opencode --job JOB_ID --review
```

ファイルを直接編集させる場合は、信頼できる作業ディレクトリで明示的に指定します。

```sh
taxion dev provider run --provider opencode --job JOB_ID --review --allow-coder-tools --working-directory /path/to/work
```

### Coder終了後に一時停止して続行する

`--pause-after-coder` を指定すると、Coderの正常な応答後に会話と取得可能な差分を保存してレビュー前に終了します。続行時は、停止時の案内、子プロセス、実際のファイル変更を手動で確認したうえで、最初と同じ `--store` と `--working-directory` を指定します。

```sh
taxion run --store /path/to/jobs.sqlite --request "依頼内容" --working-directory /path/to/work --allow-coder-tools --pause-after-coder
taxion run --store /path/to/jobs.sqlite --job JOB_ID --request "残りの作業を続ける" --working-directory /path/to/work --allow-coder-tools
```

続行は保存済みの会話と、保存時点の過去の差分を新しいProvider sessionへ渡します。保存時の差分は現在のファイルとの一致を確認しません。続行時のレビュー差分はPlanner完了後、Coder開始前に取得する基準との差分だけです。続行開始後でも基準取得前に行われた変更や、基準時点ですでに存在する変更は含まれないため、実際のファイルを別途確認してください。作業ディレクトリの一致や終了後の子プロセス停止は自動検証しません。失敗や中断で結果が不明な実行は回復機能で再開せず、結果を確認せずに操作を再送しません。

正常終了を記録できなかった実行、会話を持つ未追跡のJob、完了記録後に履歴が変更されたJobは結果不明として再実行を拒否します。0.1以前のローカルJobの会話も、正常終了済みでも同じJobでのProvider実行には引き継げません。会話の表示は完了を証明しないため、記録と作業ディレクトリを保全し、子プロセスやファイル変更を手動で確認するまで新規Jobを含む作業を再開しないでください。確認後も結果不明の操作を新しいJobで再送したり、拒否を回避したりしないでください。

CoderはOS隔離されず、指定ディレクトリ外やネットワークにもアクセスできます。失敗時の変更は残り、終了後の子プロセス停止も保証されません。差分に含まれない変更や確認後の変更は検知できないため、秘密情報を含む作業領域には注意してください。状態の手動確認までは作業領域を隔離し、この経路はJob完了を保証しません。

### Copilot CLI接続のスモークテスト

```sh
taxion dev provider login
taxion dev provider run --prompt "この依頼を一文で要約してください"
```

Copilot CLIとOpenCodeは単体CLIと同じOSユーザーの既存プロファイル、認証、環境変数と設定を使います。Taxionは通常のHOMEやWindowsのUSERPROFILE/APPDATAを別プロファイルへ置換せず、既存プロファイルの権限を書き換えません。ACP Adapterの明示的なHomeDirectory指定は別プロファイルを選ぶ用途として維持しますが、既存ディレクトリのACL変更許可とは扱いません。Providerのtool permission requestはすべて拒否されます。このコマンドはACP接続と応答取得の確認用であり、Jobに束縛したPlanner / Coder実行ではありません。GitHub Actions artifactから取得した場合は、ZIP展開後に`chmod +x ./taxion`を実行してください。

OpenCodeのモデルは通常のCLI設定に従い、Taxionが固定モデルの設定ファイルを生成することはありません。

JobはSQLiteへtransactionで保存し、Command receiptとpayload hashを照合します。既定の保存先はOSのユーザー設定ディレクトリ配下の taxion/jobs.sqlite です。`--store` で保存先を明示できます。

保存形式はschema version 5です。旧版からの更新前に旧Taxionプロセスを停止し、DBをバックアップしてください。version 3はDBを開いたとき自動更新され、旧版では開けなくなります。会話のある旧ローカルJobは、正常終了済みでも会話は読めますが、同じJobでのProvider実行はできません。[更新・バックアップ手順](docs/usage.md#保存先)と未完了Jobの制約を確認してください。利用量の確認と制限はProviderに任せ、Taxionには記録しません。

UnixではSQLiteを開く前にデータベースと既存のjournalファイルの権限を所有者のみの読み書きに制限します。保存先には、ほかのユーザーがファイルを置き換えられないディレクトリを指定してください。

Windowsでは既存ディレクトリ、通常プロファイル、temp/worktreeやネットワークドライブのACL・継承を自動変更しません。保存物は私有のユーザー設定ディレクトリ等へ置き、権限不足をACL書換や昇格で解消しません。ネットワークドライブでの動作は未検証です。

Trusted JobではPlanningAuthorizationの発行・永続化と、Taskless PLANNERのRoleExecution / Provider Start intentの記録まで利用できます。Start intentの記録はProvider実行やplanning完了の証拠ではありません。ローカル実行はTrusted JobのPlanner / Coder実行やJob完了を表しません。

## 仕様・設計・受入れ

- [Product Contract](docs/specifications/product-contract.md): 利用者シナリオ、Job lifecycle、権限、内部JobMessage、外部A2A、永続化、Worktreeの製品契約。
- [Runtime Boundaries](docs/design/runtime-boundaries.md): 論理コンポーネント、信頼境界、Command / Provider / A2A / Recoveryのデータフロー。
- [Product Acceptance Test Specification](docs/test-specs/product-acceptance.md): 証拠水準とJob完遂を確認する受入れシナリオ。

## 開発・運用

開発時の品質基準は[Development Quality Gates](docs/development/quality-gates.md)を参照してください。

## 設計判断

採用済み設計判断は [ADR index](docs/adr/README.md) を参照してください。製品目的と再構築原則の根拠となった旧設計判断は、アーカイブ済みリポジトリの原本を参照して再構成しています。旧Git履歴をこのリポジトリへ移植していません。
