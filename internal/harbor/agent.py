from __future__ import annotations

import json
import os
import shlex
from pathlib import Path
from typing import override

from harbor.agents.base import BaseAgent
from harbor.environments.base import BaseEnvironment
from harbor.models.agent.context import AgentContext


class EvalProcessV1Agent(BaseAgent):
    """Dedicated eval-process/1 Harbor agent bridge (never uses oracle solution channel)."""

    @staticmethod
    @override
    def name() -> str:
        return "eval-process-v1"

    def __init__(
        self,
        logs_dir: Path,
        model_name: str | None = None,
        logger=None,
        mcp_servers=None,
        skills_dir: str | None = None,
        *,
        task_dir: str | Path | None = None,
        adapter_cmd: str | None = None,
        extra_env: dict[str, str] | None = None,
        **kwargs,
    ):
        super().__init__(
            logs_dir=logs_dir,
            model_name=model_name,
            logger=logger,
            mcp_servers=mcp_servers,
            skills_dir=skills_dir,
            extra_env=extra_env,
            **kwargs,
        )
        self._task_dir = Path(task_dir) if task_dir else None
        self._adapter_cmd = adapter_cmd or os.environ.get("DFS_EVAL_SUBJECT_CMD", "/opt/subject/entrypoint")

    @override
    def version(self) -> str:
        return "1.0.0"

    @override
    async def setup(self, environment: BaseEnvironment) -> None:
        await environment.exec(
            command="mkdir -p /agent_io/in /agent_io/out /logs/agent && chmod 0777 /agent_io /agent_io/in /agent_io/out",
            user="root",
        )
        if self._task_dir is not None:
            input_dir = self._task_dir / "agent_input"
            if input_dir.exists():
                await environment.upload_dir(source_dir=input_dir, target_dir="/agent_io/in")
                await environment.exec(command="chmod -R a+rX /agent_io/in", user="root")
        desc = await environment.exec(command=f"{self._adapter_cmd} describe")
        self.logs_dir.mkdir(parents=True, exist_ok=True)
        if desc.stdout:
            (self.logs_dir / "describe.json").write_text(desc.stdout, encoding="utf-8")
        cid = await environment.exec(command="hostname")
        if cid.stdout:
            (self.logs_dir / "agent_container_id.txt").write_text(cid.stdout, encoding="utf-8")

    @override
    async def run(
        self,
        instruction: str,
        environment: BaseEnvironment,
        context: AgentContext,
    ) -> None:
        _ = instruction
        env_prefix = ""
        if self._extra_env:
            pairs = " ".join(f"{k}={shlex.quote(v)}" for k, v in sorted(self._extra_env.items()))
            env_prefix = f"env {pairs} "
        res = await environment.exec(command=f"{env_prefix}{self._adapter_cmd} run /agent_io/in /agent_io/out")
        self.logs_dir.mkdir(parents=True, exist_ok=True)
        out_logs = self.logs_dir / "out"
        out_logs.mkdir(parents=True, exist_ok=True)
        await environment.download_dir(source_dir="/agent_io/out", target_dir=out_logs)
        result_path = out_logs / "result.json"
        if result_path.exists():
            try:
                parsed = json.loads(result_path.read_text(encoding="utf-8"))
                context.metadata = {"protocol": parsed.get("protocol"), "outcome": parsed.get("outcome")}
            except Exception:
                pass
        if res.return_code != 0:
            context.metadata = {**(context.metadata or {}), "exit_code": res.return_code}
