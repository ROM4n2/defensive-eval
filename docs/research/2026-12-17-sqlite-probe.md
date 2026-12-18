# SQLite 单机调度探针：两个进程争写与未提交关闭

2026-12-17 · [研究正文](2026-12-17-evaluation-contracts.md) · [ADR-0003](../adr/0003-evaluation-contracts.md)

**问题**：一个连接持有写事务时，另一连接能否再次取得写权？读者会不会看到未提交状态？关闭连接会不会留下只有判定、没有证据引用的半次提交？

**结果：PASS，限下列场景。** 本机 Windows、PowerShell 7、`sqlite3 -version` 为 3.50.6（32 位 CLI），使用本地磁盘的新建库，非 WAL。一次运行的 8 条断言结果：

```text
PASS delete,3,1
PASS rival writer busy
PASS ready
PASS 0,0,claimed|1
PASS done
PASS claimed,0,0
PASS 1
PASS done|blob,ok
```

- 回读 DELETE、EXTRA=3、外键开启。第一个进程持有写事务时，第二个立即写入得到预期的 `database is locked`；另一个短读仍见 ready。首个提交后重复认领、旧世代回写均影响零行。
- 连接在事务内见 done，未执行 COMMIT 即正常关闭。重开只见 claimed，裁决和原件索引均为零。完整提交后再打开，关联结果可读取，外键检查无行，完整性检查为 ok。
- **没有测试**强制杀进程、断电、跨系统实际扣费、实际 Go 驱动、真实外部文件发布与损坏、吞吐或多机故障。这里的 blob 只是索引占位值。测试表故意简化，只验证数据库原语，不是生产建表脚本或完整的世代控制实现。

## 复现

在独立研究工作区、已排除的 `.dfs/` 中执行。每次生成全新随机文件名，保留该次私有数据库，不触碰历史实验或生产库。第二个写入进程必须返回预期的锁冲突；其他失败终止检查。

```powershell
$ErrorActionPreference='Stop'
$exe=(Get-Command sqlite3 -CommandType Application).Source
$dir=Join-Path (Get-Location) '.dfs/research'
$null=New-Item -ItemType Directory -Force -Path $dir
$db=Join-Path $dir ("probe-"+[guid]::NewGuid().ToString('N')+".db")
function Invoke-ProbeSql([string]$sql,[string]$want) {
    $lines=@(".bail on", "PRAGMA foreign_keys=ON; PRAGMA synchronous=EXTRA;", $sql) | & $exe $db
    if ($LASTEXITCODE -ne 0 -or ($lines -join ',') -cne $want) {throw "SQLite exit=$LASTEXITCODE output=$lines expected=$want"}
    "PASS $want"
}
Invoke-ProbeSql @'
PRAGMA journal_mode=DELETE;
PRAGMA synchronous;
PRAGMA foreign_keys;
CREATE TABLE trial(id TEXT PRIMARY KEY, state TEXT NOT NULL, epoch INTEGER NOT NULL) STRICT;
CREATE TABLE evidence(digest TEXT PRIMARY KEY) STRICT;
CREATE TABLE verdict(trial TEXT PRIMARY KEY REFERENCES trial(id), digest TEXT NOT NULL REFERENCES evidence(digest)) STRICT;
INSERT INTO trial VALUES('T','ready',0);
'@ 'delete,3,1'
$psi=[Diagnostics.ProcessStartInfo]::new()
$psi.FileName=$exe
$psi.ArgumentList.Add($db)
$psi.UseShellExecute=$false
$psi.CreateNoWindow=$true
$psi.RedirectStandardInput=$true
$psi.RedirectStandardOutput=$true
$psi.RedirectStandardError=$true
$writer=[Diagnostics.Process]::Start($psi)
try {
    $writer.StandardInput.WriteLine(".bail on")
    $writer.StandardInput.WriteLine("PRAGMA synchronous=EXTRA; BEGIN IMMEDIATE; UPDATE trial SET state='claimed',epoch=1 WHERE id='T' AND state='ready';")
    $writer.StandardInput.WriteLine(".print locked")
    $writer.StandardInput.Flush()
    $result=$writer.StandardOutput.ReadLineAsync()
    if (!$result.Wait(4000) -or $result.Result -ne 'locked'){throw 'lock handshake failed'}
    $busy=@('BEGIN IMMEDIATE;') | & $exe $db 2>&1
    if ($LASTEXITCODE -eq 0 -or "$busy" -notmatch 'database is locked'){throw "lock exclusion failed: $busy"}
    "PASS rival writer busy"
    Invoke-ProbeSql "SELECT state FROM trial;" 'ready'
    $writer.StandardInput.WriteLine("COMMIT;")
} finally {
    $writer.StandardInput.Close()
    if (!$writer.WaitForExit(5000) -or $writer.ExitCode -ne 0){throw $writer.StandardError.ReadToEnd()}
    $writer.Dispose()
}
Invoke-ProbeSql @'
UPDATE trial SET state='claimed',epoch=epoch+1 WHERE id='T' AND state='ready';
SELECT changes();
UPDATE trial SET state='done' WHERE id='T' AND state='claimed' AND epoch=0;
SELECT changes();
SELECT state,epoch FROM trial;
'@ '0,0,claimed|1'
Invoke-ProbeSql @'
BEGIN IMMEDIATE;
INSERT INTO evidence VALUES('blob');
INSERT INTO verdict VALUES('T','blob');
UPDATE trial SET state='done' WHERE id='T' AND epoch=1;
SELECT state FROM trial;
'@ 'done'
Invoke-ProbeSql "SELECT state FROM trial; SELECT count(*) FROM verdict; SELECT count(*) FROM evidence;" 'claimed,0,0'
Invoke-ProbeSql @'
BEGIN IMMEDIATE;
INSERT INTO evidence VALUES('blob');
INSERT INTO verdict VALUES('T','blob');
UPDATE trial SET state='done' WHERE id='T' AND state='claimed' AND epoch=1;
SELECT changes();
COMMIT;
'@ '1'
Invoke-ProbeSql "SELECT state,digest FROM trial JOIN verdict ON trial.id=verdict.trial; PRAGMA foreign_key_check; PRAGMA integrity_check;" 'done|blob,ok'
```
