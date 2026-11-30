# CLI使用方法

## ローカル協調実行

ローカル協調実行はLinux/Windowsで利用できます。Copilot CLIとGit、Linuxでは`diff`も必要です。Windowsの差分はGitで比較します。Copilot/OpenCodeは同じOSユーザーの単体CLIと同じ既存プロファイル・認証・設定を使います。すでにログイン済みなら追加のログインは不要です。ACP起動時はCopilotの自動更新を無効にし、TaxionからCLIを更新しません。

```sh
# 通常のCopilotプロファイルにログインが必要な場合だけ
taxion provider login
taxion run --request "依頼内容" --working-directory /path/to/work --allow-coder-tools
```

Plannerの計画、Coderの作業、Reviewerの指摘、Coderの修正、再レビューを順に実行し、会話をローカルJobに保存します。表示されたJob IDは `taxion job show <job-id>` で参照できます。`--store` で保存先、`--timeout` で実行期限を変更できます。

Providerの応答テキストはTurn完了を待たずstderrへ中継します。既存terminalや親CLIのbackground shell出力で進行中の会話を確認できます（Copilot CLIの`/tasks`はlive shell出力を表示します）。Taxion独自の子agent窓は作りません。部分テキストは完了・成功の証拠ではなく、保存された最終会話と実際の成果を別途確認してください。Provider内部の子sessionを親CLIのnative子agent一覧へ登録する機能や、思考・全toolイベントの中継は含みません。

`--pause-after-coder` はCoderの正常な応答後、レビュー前に会話と取得可能な差分を保存して終了します。終了時の案内と子プロセスの停止、実際の変更を確認した後、同じ保存先と作業ディレクトリで続行できます。

```sh
taxion run --request "依頼内容" --working-directory /path/to/work --allow-coder-tools --pause-after-coder
taxion run --job <job-id> --request "残りの作業を続ける" --working-directory /path/to/work --allow-coder-tools
```

続行は新しいProvider sessionで、保存済みの会話と差分をPlanner、Coder、Reviewerへ送ります。保存時の差分は過去の記録であり、現在のファイルとの一致は確認しません。続行時のレビュー用差分はPlanner完了後、Coder開始前に取得する基準との差分だけです。続行開始後でも基準取得前に行われた変更や、基準時点ですでに存在する変更は含まれないため、以前の変更は実際のファイルを別途確認してください。追跡済みファイルの現在の内容をReviewerへ渡す場合は `--review-source` を指定できます。作業ディレクトリの一致や子プロセス停止は自動検証しません。失敗や不意の中断で結果が不明な実行を再開する機能ではなく、結果不明の操作は確認せず再送しません。

各工程は情報不足時に前の工程へ質問し、回答後に同じsessionで作業を続けます。Plannerから利用者への質問は表示され、標準入力から1行で回答します。入力待ちは `--timeout` では中断されません。回答を受け取れなければ処理を停止し、保存済みの会話と変更を残します。Agentが応答先頭に `QUESTION:` を付けた場合だけ質問として扱うため、Providerが指示に従わない場合は自動転送されません。質問・回答はOrchestratorの記録として保存されます。Coderには質問への回答中もツール許可が残り、ファイルを変更しないよう求める指示は強制されません。Reviewerがレビュー中に質問した場合、その回答後に取得可能な作業領域の差分がレビュー用差分と異なれば停止します。この確認では、差分に含まれない変更や、確認後の変更は検知できません。

Job IDの出力に失敗した場合、Providerは起動せず、作成済みJobは残ります。同じ `--store` を指定した `taxion job list` で確認してください。パイプの読み手が終了した場合などは、SIGPIPEにより案内を表示せず終了することがあります。

`--consult` を指定すると、Coderに作業前の質問を一つ求め、同じPlanner sessionの回答をCoderへ返します。質問・回答は両方のReviewerにも送ります。

PlannerとReviewerは文章専用の設定で起動し、Coderの作業報告とGit差分をReviewerに渡します。ProviderプロセスはOS隔離されず、Providerのツール制御を信頼する必要があります。Coderはホストで実行され、指定ディレクトリ外やネットワークにもアクセスできます。`--allow-coder-tools` はこの実行を明示するために必須です。

差分はCoder開始前の作業ファイルとindexを基準に取得し、既存の未追跡ファイルへの変更も含みます。無視された未追跡ファイル、作業ディレクトリ外、バイナリとsubmoduleの内容は含みません。変更・削除された行や別名にコピーされた内容は送信されるため、秘密情報を含む作業領域には注意してください。差分は固定された成果物ではなく、他プロセスによって変更される可能性があります。Gitリポジトリでない場合など、Gitの確認ができない場合は警告してテキストだけをレビューします。未解決の競合、8 MiBを超える変更ファイルや差分などの取得エラーでは終了します。比較用の一時ファイルはLinuxでは所有者のみが読めるディレクトリ、WindowsではOSの継承権限を使う標準の一時保存先に置いて削除します。Windowsの保存先は私有の適切な場所を使い、TaxionはACLを修復しません。強制終了時には残ることがあります。失敗時も保存済みの会話とファイル変更は残り、自動再開は保証されません。成功・失敗にかかわらず終了後の子プロセス停止は保証されず、作業ディレクトリが変更される可能性があります。状態を手動で確認するまでは作業領域を隔離し、再開や別Jobでの作業を行わないでください。Taxionはこの隔離を強制しません。

同じ保存先とJobを使うローカル実行は、Provider起動前に実行中の記録を保存します。正常終了を記録できなかった実行、会話を持つ未追跡のJob、完了記録後に履歴が変更されたJobは、結果不明として再実行を拒否します。0.1以前の会話のあるローカルJobは、正常終了済みでも同じJobでのProvider実行はできません。会話は `taxion job show` で読めますが、Providerへの結果照会や自動回復はありません。起動前のエラーでも拒否が残ることがあり、手動確認後に拒否を解除する操作もありません。別Jobや別の保存先で回避せず、記録と作業領域を保全して手動で確認してください。`--job` を指定しない開発用Provider実行にはこの保護がありません。

0.1の会話を別の作業に引き継ぐ場合、旧プロセスの停止・DBバックアップと移行については[保存先](#保存先)を先に確認してください。会話の表示は実行の完了を証明しません。結果不明の操作と作業領域を手動で確認し、子プロセスが残っていないことも確認するまでは、新規Jobを含め作業を再開せず、記録と作業領域を保全してください。確認後も、結果不明の操作を新規Jobで再送したり、拒否を回避したりしないでください。

1. `taxion job show --store <保存先> <旧job-id>` で保存された依頼と会話を確認します。既定の保存先なら `--store` を省略します。
2. 必要な部分だけを選び、秘密情報を除いて、新しい依頼とともに所有者だけが読めるファイルに保存します。シェルへの直接貼り付けはせず、例えば `taxion run --store <保存先> --request "$(cat /path/to/request.txt)" --working-directory /path/to/work --allow-coder-tools` と渡します。これは新しいJobであり、旧Jobの自動再開やProvider sessionの引き継ぎではありません。依頼はProviderに送信され、プロセス一覧にも見える可能性があります。依頼ファイルも安全に管理してください。

Provider親プロセス終了後も標準出力を読み切れない場合はエラーとします。出力の遅延と子プロセスによるパイプ保持は区別できません。標準出力の終了だけでも子プロセスの停止は証明できません。

この経路はOIDC認証、JobApproval、操作単位の許可やJob完了を記録しません。会話の一巡はレビュー合格や作業完了の保証ではありません。

### 外部エージェントによる操作

v0.1.0には次の3コマンドがありません。これらを含む版を入手するか、次のようにソースからビルドします。

```sh
git clone https://github.com/hiono/taxion.git
cd taxion
go build -o ./taxion ./cmd/taxion
./taxion init --dir /path/to/work
./taxion ready
./taxion doctor
```

`init` は `.agents/skills/taxion-local/SKILL.md` に実行したバイナリのパス、バージョン、SHA-256を記録し、異なる既存ファイルを上書きしません。対象プロジェクト内で新しいエージェントセッションを開始し、このSkillを読み込んでください。互換性のない別のTaxion管理Skillが有効なセッションでは、そのSkillを使わずに操作できるとは限りません。`doctor` は対応OS（Linux/Windows）、Copilot CLIとGit、Linuxでは`diff`の有無も確認します。認証やProviderへの接続は確認しません。Windows PowerShellでは、引用した実行ファイルの前に`&`を付けます。LinuxのFIFO手順はWindowsへ移植せず、既存の対話標準入力を使います。

更新前に作成したSkillは旧バイナリを指定したままです。内容を確認して保全し、新版用のSkillを設置してから新しいセッションで読み込んでください。`init` は異なる既存Skillを自動更新しません。

外部エージェントは、依頼内容と作業ディレクトリを利用者と共有し、Coderのホスト実行が許可されていることを確認します。ProviderとCoderはOS隔離されないため、信頼できる作業ディレクトリを使います。依頼と差分はProviderへ送られるため、秘密情報を含めないでください。

1. Skillに記録されたバイナリの `version` とCopilot CLIの有無を確認します。ログインが必要な場合は、同じバイナリの `provider login` を使用します。
2. 利用者の依頼を `--request`、対象を `--working-directory` に指定し、同じバイナリの `run` を実行します。依頼文はシェルでコマンドとして解釈せず、一つの引数として渡します。`--consult` は必要な場合だけ指定します。
3. 表示されたJob IDと、指定した場合は `--store` のパスを控えます。保存内容は同じバイナリの `job show --store <path> <job-id>` で確認できます。既定の保存先を使った場合は `--store` を省略します。
4. 実際のファイル変更、確認できたテスト結果、Reviewerの指摘を確認して報告します。会話の終了だけで成功やレビュー合格と判断せず、Gitへのマージが必要な場合は最新の対象を独立してレビューします。

実行が失敗・中断した場合は、保存された会話と作業ディレクトリを確認します。同じJobの自動再開やProvider操作の結果照会はなく、結果不明の操作は再送しません。保存済みの変更と会話を残し、未確認の状態を報告します。

v0.1.0には `init`、`ready`、`doctor` はありません。すでに有効な別バージョンの運用Skillとの互換性は保証しません。

## OIDC認証

Trusted Job作成では、管理者が設定したOIDC issuer / client ID / audienceを使用します。Identity Providerにはloopback redirect URIを登録してください。

```sh
export TAXION_OIDC_ISSUER="https://identity.example"
export TAXION_OIDC_CLIENT_ID="taxion-cli"
export TAXION_OIDC_AUDIENCE="taxion-cli"
export TAXION_OIDC_REDIRECT_URI="http://127.0.0.1:8765/callback"

taxion auth login
```

`taxion auth login` はAuthorization Code Flow with PKCEを実行し、state、PKCE、ID Token署名、issuer、audience、有効期限、nonceを検証します。認証URLをブラウザーで開いて認証を完了してください。検証成功後にHUMAN Principal IDを表示します。ID Token、access token、refresh token、cookie、ログインSessionは保存しません。このコマンド単独ではJobを作成しません。

## Trusted Jobの作成

```sh
taxion job create --request "I have several ideas for a small product. Help me clarify the goal and build it."
```

このコマンドはOIDC認証成功後にDRAFT Jobを作成します。原文依頼、HUMAN Principal、issuer / subject、CLI ingress source、認証時刻、受付時刻、request identity、原文依頼SHA-256、provenance schema versionをIntakeProvenanceとして保持し、JobAggregateとCommand receiptを同一SQLite transactionで保存します。token、cookie、Authorization headerはJobやprovenanceへ保存しません。

認証失敗、Principal検証失敗、provenance検証失敗、transaction失敗ではJobを作成しません。Job作成はDRAFT状態までであり、JobApproval、PlanningAuthorization、Planner実行、Agent実行を付与しません。

## PlanningAuthorizationの発行

Trusted DRAFT Jobに対して、明示的にbounded planning grantを発行します。

```sh
taxion job authorize-planning \
  --provider openai \
  --account primary \
  --configuration-sha256 <64-hex> \
  --repository https://github.com/example/project \
  --commit <40-hex> \
  --read-only-mode snapshot \
  --read-only-reference snapshot_<id> \
  --read-only-sha256 <64-hex> \
  --deadline <RFC3339> \
  job_<id>
```

OIDCで再認証し、認証済みHUMAN PrincipalがJobのIntakeProvenanceと一致することを検証します。grantはJob ID、原文依頼digest、Provider / account / configuration、repository URLとimmutable commit、read-only snapshotまたは明示文書のidentityとdigest、deadlineへ束縛します。Provider configurationの秘密情報は入力・保存しません。

許可effectはrepository readに限定します。JobはDRAFTのままであり、JobApproval、実装Task、write、validation、commit、publish、任意network access、external mutation、Planner実行を許可しません。このコマンドはgrantを永続化するだけで、Providerを起動しません。

成功時に表示されるCommand IDは、同じ要求を再送するときに`--command-id`へ指定します。同一Command ID・同一要求は同じreceiptへ収束し、異なる要求での再利用は拒否します。

read-only boundaryには、内容digestを持つimmutable snapshotまたは明示文書セットを指定します。参照先の実体検証とProvider側のread-only強制は、後続のProvider実行機能で行います。

## Taskless PLANNERの開始要求

有効なPlanningAuthorizationを指定し、Taskless PLANNER RoleExecutionとProvider Start intentをJobAggregateへ記録します。

```sh
taxion job start-planning \
  --authorization-id plan_auth_<id> \
  job_<id>
```

OIDCで再認証し、認証済みHUMAN Principal、DRAFT Job、grantの有効期間、Job / request digest、Provider / account / configuration、read-only context、permitted effects、deadlineを再検証します。RoleExecutionはPLANNERとして作成し、TaskIDは持ちません。RoleExecution、Provider Start intent、Command receiptは同一SQLite transactionで保存します。

このコマンドはProviderを起動しません。Provider呼出しはStart intentのcommit確認後にProvider Adapterが行う後続機能です。JobはDRAFTのままであり、Task、JobApproval、write、commit、publish、external mutationを許可しません。

成功時に表示されるCommand IDは、同じ要求を再送するときに`--command-id`へ指定します。同一Command ID・同一要求は同じreceiptへ収束し、異なる要求での再利用は拒否します。

## ローカルDRAFT Jobの作成

```sh
taxion dev job create --request "Local untrusted DRAFT for development."
```

この明示的な`dev`コマンドは、開発および永続化テスト専用の未認証DRAFT Jobを作成します。IntakeProvenanceを持たず、Trusted Ingress、認証済みJob intake、JobApprovalを表すものではありません。

作成したJobの依頼をProviderへ渡す場合、`taxion dev provider run --job <job-id>`を使います。別の指示を渡す場合は`--prompt`を指定します。これは認可済みJobの実行ではありません。

`--review --allow-coder-tools`を指定すると、Coderのツール権限要求を許可し、作業ディレクトリで直接編集させます。OS隔離はなく、ディレクトリ外やネットワークにもアクセス可能です。失敗時も変更は残り、終了後の子プロセス停止は保証されません。PlannerとReviewerのツール権限要求は拒否しますが、Provider自体もOSで隔離されていません。

Gitリポジトリでは、Planner完了後、Coder開始前に取得した作業ファイルとindexを基準とする差分をReviewerのProviderに送ります。基準取得時点ですでに存在する変更は含まれず、別途確認が必要です。実行中に変更・削除された既存の未追跡ファイルや、新たに作成された未追跡ファイルも含みます。無視された未追跡ファイル、作業ディレクトリ外、バイナリとsubmoduleの内容は含みません。既存の未追跡ファイルを別名にコピーした場合は区別できません。作業領域は取得中・取得後にも変更される可能性があるため、完全な独立検証は保証されません。Gitリポジトリでない場合など、Gitの確認ができない場合は警告してテキストだけをレビューします。未解決の競合、8 MiBを超える変更ファイルや差分などの取得エラーでは終了し、変更は残ります。

安全なGit作業領域の差分取得と `--review-source` はLinux/Windowsに対応します。Windowsでは作業ディレクトリのハンドルを実行中保持して置換を防ぎ、終了時に閉じます。ディレクトリや通常プロファイルのACL・継承を自動変更せず、保存先の権限不足を昇格やACL変更で解決しません。一時保存物はOSの標準継承権限を使うため、適切な私有のユーザー保存先を使用してください。ネットワークドライブは未検証です。その他のOSでGit作業領域の差分や選択sourceを必要とする場合は未対応として停止します。

Reviewerに追加のコード・仕様資料を渡す場合は、`taxion run`または`taxion dev provider run --review`に`--review-source <相対パス>`を繰り返し指定します。指定したパスだけを、作業ディレクトリ内のGit追跡済み通常テキストファイルからProvider起動前に読み取り、有効性とサイズを検証します。Coder実行後も各レビュー直前に再読み取りします。自動探索はせず、Git追跡外のファイル（ignoredな未追跡ファイルを含む）、symlink、バイナリ、合計256 KiBを超える資料は渡しません。指定資料の網羅性は保証せず、Reviewerの記録にもその制約を残します。資料を指定しない場合もテキストレビューは続行しますが、独立したコード・仕様検証は未実施と明示します。Providerに送る資料に秘密情報を含めないでください。

## Jobの表示

```sh
taxion job show job_<id>
```

Jobの保存内容をJSONで表示します。payload hashとdomain validationに失敗した場合は読み取りを拒否します。

## Jobの一覧表示

```sh
taxion job list
taxion job list --limit 100
```

更新日時の降順でJobを一覧表示します。

## 保存先

既定のSQLite databaseはOSのユーザー設定ディレクトリ配下の`taxion/jobs.sqlite`に作成します。保存先を変更する場合は各コマンドに`--store`を指定します。

```sh
taxion job create --store ./taxion.sqlite --request "Trusted request."
taxion dev job create --store ./taxion-local.sqlite --request "Local request."
taxion job list --store ./taxion.sqlite
```

SQLite databaseとWALファイルは秘密情報を含む可能性があるため、Gitへ追加しないでください。

保存形式はschema version 5です。version 3は `job show` や `job list` でもDBを開くと自動更新され、既存Jobは読み取れます。更新前に同じDBを使う旧Taxionプロセスをすべて停止し、再起動されないことを確認してください。旧プロセスはガードを認識せず、更新後も稼働していれば回避できます。新版は旧プロセスの停止を確認できません。子プロセスが残って作業領域を変更する可能性は別途確認し、結果不明のJobと作業領域は保全してください。

version 1・2や別の開発版のversion 4は変更せず拒否します。version 5は既存の0.4開発版では読めず、将来の移行対応が必要です。

更新前にSQLiteのバックアップ機能でDBの一貫したコピーを作り、安全な場所に保管してください。例えば `sqlite3` がある場合、実際のDBパスを `DB` に指定し、保護された作業ディレクトリで次を実行します。新しい `taxion-backup` ディレクトリを作るため、既存のバックアップは上書きしません。

```sh
DB=/path/to/jobs.sqlite
test -f "$DB" && (umask 077; mkdir taxion-backup && sqlite3 "$DB" ".backup 'taxion-backup/jobs.sqlite'")
```

WALに未反映の変更があり得るため、稼働中の `jobs.sqlite` だけをコピーしないでください。バックアップには会話などの秘密情報が含まれます。新版で開いたDBは旧版に戻せません。バックアップを復元しても、その取得後の実行記録は含まれないため、結果不明の操作を再送したり別Jobで回避したりしないでください。

## 現在の制限

Trusted JobではOIDC認証済みDRAFT Jobの作成、PlanningAuthorizationの発行、Taskless PLANNERのStart intentの保存までを提供します。Start intentはProviderを起動しません。ローカル協調実行はTrusted Jobの実行・完了や中断後の自動再開ではありません。
