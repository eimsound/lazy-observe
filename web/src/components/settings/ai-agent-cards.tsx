import { useState } from "react";
import { useTranslation } from "react-i18next";
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { Copy, Plus, RefreshCw } from "lucide-react";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "@/components/ui/dialog";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { createAiAgentToken, listAiAgents, listAiAgentTokens, revokeAiAgentToken, type AiAgentToken } from "@/lib/api/ai";
import { formatDateTime } from "@/lib/format";
import dayjs from "@/lib/dayjs";
import { AiQueryContent, AiSettingsSection } from "./ai-settings-section";

const tokenKey = ["ai-agent-tokens"];
const timestamp = (iso: string) => formatDateTime(dayjs(iso).valueOf());
const tableClass = "w-full whitespace-nowrap text-left text-sm [&_td]:py-2 [&_th]:pb-2 [&_th]:text-xs " +
  "[&_th]:font-medium [&_th]:text-muted-foreground [&_tr]:border-b [&_td]:pr-4 [&_th]:pr-4 " +
  "[&_td:last-child]:pr-0 [&_th:last-child]:pr-0 [&_tbody_tr:last-child]:border-0";

export function AgentTokensCard() {
  const { t } = useTranslation();
  const [creating, setCreating] = useState(false);
  const [token, setToken] = useState<AiAgentToken | null>(null);
  const query = useQuery({
    queryKey: tokenKey, queryFn: ({ signal }) => listAiAgentTokens(signal), retry: false,
  });
  return (
    <AiSettingsSection title={t("aiSettings.tokens")} action={
      <Button variant="outline" size="sm" className="[&_svg]:size-3.5" onClick={() => setCreating(true)}>
        <Plus />{t("aiSettings.createToken")}
      </Button>
    }>
      <AiQueryContent query={query} empty={t("aiSettings.noTokens")}>{(tokens) => (
        <div className="overflow-x-auto">
          <table className={tableClass} aria-label={t("aiSettings.tokens")}>
            <thead>
              <tr>
                <th>{t("common.name")}</th><th>{t("aiSettings.prefix")}</th>
                <th>{t("aiSettings.creator")}</th><th>{t("common.createdAt")}</th>
                <th>{t("aiSettings.lastUsed")}</th><th>{t("common.status")}</th>
                <th className="text-right">{t("common.actions")}</th>
              </tr>
            </thead>
            <tbody>
              {tokens.map((item) => (
                <tr key={item.id}>
                  <td className="max-w-48 whitespace-normal break-words">{item.name}</td>
                  <td className="font-mono text-xs">{item.prefix}</td>
                  <td>{item.created_by}</td>
                  <td className="text-xs tabular-nums">{timestamp(item.created_at)}</td>
                  <td className="text-xs tabular-nums">{item.last_used_at ? timestamp(item.last_used_at) : "—"}</td>
                  <td><Badge variant={item.revoked ? "outline" : "secondary"}>
                    {item.revoked ? t("aiSettings.revoked") : t("aiSettings.active")}
                  </Badge></td>
                  <td className="text-right">
                    {!item.revoked && (
                      <Button size="sm" variant="outline" className="h-7 px-2 text-destructive" onClick={() => setToken(item)}>
                        {t("common.revoke")}
                      </Button>
                    )}
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      )}</AiQueryContent>
      {creating && <CreateAgentTokenDialog close={() => setCreating(false)} />}
      {token && <RevokeAgentTokenDialog key={token.id} token={token} close={() => setToken(null)} />}
    </AiSettingsSection>
  );
}

function CreateAgentTokenDialog({ close }: { close: () => void }) {
  const { t } = useTranslation();
  const client = useQueryClient();
  const [name, setName] = useState("");
  const [value, setValue] = useState("");
  const [busy, setBusy] = useState(false);
  const [copied, setCopied] = useState(false);
  const [error, setError] = useState("");

  // Keep the one-time response out of both the query cache and the mutation cache.
  async function create() {
    setBusy(true);
    setError("");
    try {
      const issued = await createAiAgentToken(name.trim());
      setValue(issued.value);
      void client.invalidateQueries({ queryKey: tokenKey });
    } catch {
      setError(t("aiSettings.createError"));
    } finally {
      setBusy(false);
    }
  }

  async function copy() {
    setError("");
    try {
      await navigator.clipboard.writeText(value);
      setCopied(true);
    } catch {
      setCopied(false);
      setError(t("common.copyFailed"));
    }
  }

  return (
    <Dialog open onOpenChange={(open) => { if (!open && !busy) close(); }}>
      <DialogContent data-lo-block hideClose>
        <DialogHeader>
          <DialogTitle className="text-sm">{t("aiSettings.createToken")}</DialogTitle>
          <DialogDescription className="text-xs">{t("common.tokenCopyOnce")}</DialogDescription>
        </DialogHeader>
        {value ? (
          <>
            <code className="select-all break-all rounded-md bg-muted p-3 text-xs">{value}</code>
            <DialogFooter>
              <Button size="sm" variant="outline" onClick={close}>{t("common.close")}</Button>
              <Button size="sm" className="[&_svg]:size-3.5" onClick={() => void copy()}>
                <Copy />{copied ? t("common.copied") : t("common.copy")}
              </Button>
            </DialogFooter>
          </>
        ) : (
          <form className="space-y-4" onSubmit={(event) => { event.preventDefault(); void create(); }}>
            <div className="space-y-1.5">
              <Label className="text-xs" htmlFor="agent-token-name">{t("aiSettings.tokenName")}</Label>
              <Input id="agent-token-name" name="name" className="h-8 text-xs" autoComplete="off"
                value={name} required disabled={busy} onChange={(event) => setName(event.target.value)} />
            </div>
            <DialogFooter>
              <Button type="button" size="sm" variant="outline" disabled={busy} onClick={close}>{t("common.cancel")}</Button>
              <Button type="submit" size="sm" disabled={busy || !name.trim() || [...name.trim()].length > 128}>
                {t("common.create")}
              </Button>
            </DialogFooter>
          </form>
        )}
        {error && <p className="text-xs text-destructive" role="alert">{error}</p>}
      </DialogContent>
    </Dialog>
  );
}

function RevokeAgentTokenDialog({ token, close }: { token: AiAgentToken; close: () => void }) {
  const { t } = useTranslation();
  const client = useQueryClient();
  const [busy, setBusy] = useState(false);
  const [failed, setFailed] = useState(false);
  async function revoke() {
    setBusy(true);
    setFailed(false);
    try {
      await revokeAiAgentToken(token.id);
      void client.invalidateQueries({ queryKey: tokenKey });
      close();
    } catch {
      setBusy(false);
      setFailed(true);
    }
  }
  return (
    <Dialog open onOpenChange={(open) => { if (!open && !busy) close(); }}>
      <DialogContent hideClose>
        <DialogHeader>
          <DialogTitle className="break-words text-sm">{t("aiSettings.revokeTitle", { name: token.name })}</DialogTitle>
          <DialogDescription className="text-xs">{t("aiSettings.revokeWarning")}</DialogDescription>
        </DialogHeader>
        {failed && <p role="alert" className="text-xs text-destructive">{t("aiSettings.revokeError")}</p>}
        <DialogFooter>
          <Button size="sm" variant="outline" disabled={busy} onClick={close}>{t("common.cancel")}</Button>
          <Button size="sm" variant="destructive" disabled={busy} onClick={() => void revoke()}>{t("common.revoke")}</Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}

export function RegisteredAgentsCard() {
  const { t } = useTranslation();
  const query = useQuery({ queryKey: ["ai-agents"], queryFn: ({ signal }) => listAiAgents(signal), retry: false });
  return (
    <AiSettingsSection title={t("aiSettings.agents")} action={
      <Button size="sm" variant="outline" className="[&_svg]:size-3.5"
        disabled={query.isFetching} onClick={() => void query.refetch()}>
        <RefreshCw className={query.isFetching ? "animate-spin" : undefined} />{t("common.refresh")}
      </Button>
    }>
      <AiQueryContent query={query} empty={t("aiSettings.noAgents")}>{(agents) => (
        <div className="overflow-x-auto">
          <table className={tableClass} aria-label={t("aiSettings.agents")}>
            <thead>
              <tr>
                <th>{t("common.name")}</th><th>{t("aiSettings.mode")}</th>
                <th>{t("aiSettings.version")}</th><th>{t("aiSettings.protocol")}</th>
                <th>{t("aiSettings.concurrency")}</th><th>{t("aiSettings.heartbeat")}</th>
                <th>{t("common.status")}</th>
              </tr>
            </thead>
            <tbody>
              {agents.map((agent) => (
                <tr key={agent.id}>
                  <td className="max-w-52 whitespace-normal break-words">
                    {agent.name}<div className="font-mono text-xs text-muted-foreground">{agent.instance_id}</div>
                  </td>
                  <td><Badge variant="outline">{agent.mode}</Badge></td>
                  <td>{agent.version}</td><td>{agent.protocol_version}</td>
                  <td className="tabular-nums">{agent.concurrency}</td>
                  <td className="text-xs tabular-nums">{timestamp(agent.last_heartbeat_at)}</td>
                  <td><Badge variant="secondary" className={agent.alive ? "text-vital-good" : "text-muted-foreground"}>
                    {agent.alive ? t("aiSettings.online") : t("aiSettings.offline")}
                  </Badge></td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      )}</AiQueryContent>
    </AiSettingsSection>
  );
}
