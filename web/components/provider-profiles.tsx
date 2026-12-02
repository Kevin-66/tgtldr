"use client";

// Not upstream: copied into tgtldr-web's components by kraken's tldr-web Dockerfile and placed at the top of
// Settings → 摘要引擎. Switches between the provider profiles kept by kraken's tldr-app patch (base URL, model and
// API key), saves the current ones as a profile, and deletes profiles. API keys stay on the server; the browser
// only sees upstream's masked form.

import { useEffect, useState } from "react";
import { AppSelect } from "@/components/app-select";
import { useToast } from "@/components/toast";
import { Button, Field, Input } from "@/components/ui";
import { notifyBootstrapRefresh, onBootstrapRefresh } from "@/lib/bootstrap-sync";
import { useI18n } from "@/lib/i18n";

type ProviderProfile = {
  id: string;
  name: string;
  baseUrl: string;
  model: string;
  apiKeyHint: string;
  active: boolean;
};

const currentValue = "__current";

async function requestProfiles(path: string, init?: RequestInit): Promise<ProviderProfile[]> {
  const response = await fetch(`/api/provider-profiles${path}`, {
    ...init,
    credentials: "include",
    headers: { "Content-Type": "application/json" },
    cache: "no-store",
  });
  if (!response.ok) {
    let message = `${response.status} ${response.statusText}`;
    try {
      const payload = (await response.json()) as { error?: string };
      if (typeof payload.error === "string") {
        message = payload.error;
      }
    } catch {
      // keep the status line
    }
    throw new Error(message);
  }
  const data = (await response.json()) as { profiles?: ProviderProfile[] | null };
  return Array.isArray(data.profiles) ? data.profiles : [];
}

function hostOf(baseUrl: string) {
  try {
    return new URL(baseUrl).host;
  } catch {
    return baseUrl;
  }
}

function asMessage(err: unknown) {
  return err instanceof Error ? err.message : String(err);
}

export function ProviderProfiles({
  onApplied,
  onBeforeSave,
}: {
  onApplied: () => Promise<void> | void;
  onBeforeSave: () => Promise<boolean>;
}) {
  const { language } = useI18n();
  const toast = useToast();
  const t = (zh: string, en: string) => (language === "en" ? en : zh);
  const [profiles, setProfiles] = useState<ProviderProfile[]>([]);
  const [busy, setBusy] = useState(false);
  const [naming, setNaming] = useState(false);
  const [name, setName] = useState("");

  async function refresh() {
    try {
      setProfiles(await requestProfiles(""));
    } catch (err) {
      toast.showError(asMessage(err));
    }
  }

  useEffect(() => {
    void refresh();
    return onBootstrapRefresh(() => void refresh());
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, []);

  const active = profiles.find((profile) => profile.active);
  const options = [
    ...(active ? [] : [{ value: currentValue, label: t("当前设置（未保存为配置）", "Current settings (not a saved profile)") }]),
    ...profiles.map((profile) => ({ value: profile.id, label: `${profile.name} · ${profile.model}` })),
  ];

  async function apply(id: string) {
    const target = profiles.find((profile) => profile.id === id);
    if (!target || target.active || busy) {
      return;
    }
    setBusy(true);
    try {
      setProfiles(await requestProfiles(`/${encodeURIComponent(id)}/apply`, { method: "POST" }));
      await onApplied();
      notifyBootstrapRefresh();
      toast.showSuccess(t(`已切换到「${target.name}」。`, `Switched to “${target.name}”.`));
    } catch (err) {
      toast.showError(asMessage(err));
    } finally {
      setBusy(false);
    }
  }

  async function saveCurrent() {
    const trimmed = name.trim();
    if (!trimmed || busy) {
      return;
    }
    setBusy(true);
    try {
      // Save the form first so a key, base URL or model typed just now is part of the profile.
      if (!(await onBeforeSave())) {
        return;
      }
      setProfiles(
        await requestProfiles("", { method: "POST", body: JSON.stringify({ name: trimmed }) }),
      );
      setNaming(false);
      setName("");
      toast.showSuccess(t(`已保存为「${trimmed}」。`, `Saved as “${trimmed}”.`));
    } catch (err) {
      toast.showError(asMessage(err));
    } finally {
      setBusy(false);
    }
  }

  async function remove(profile: ProviderProfile) {
    if (busy) {
      return;
    }
    const question = t(
      `删除服务商配置「${profile.name}」？当前使用的设置不会改变。`,
      `Delete provider profile “${profile.name}”? The settings in use stay as they are.`,
    );
    if (!window.confirm(question)) {
      return;
    }
    setBusy(true);
    try {
      setProfiles(await requestProfiles(`/${encodeURIComponent(profile.id)}`, { method: "DELETE" }));
    } catch (err) {
      toast.showError(asMessage(err));
    } finally {
      setBusy(false);
    }
  }

  function startNaming() {
    setName(active?.name ?? "");
    setNaming(true);
  }

  return (
    <Field
      as="div"
      label={t("服务商配置", "Provider profile")}
      hint={t(
        "选择后立即切换 Base URL、Model 和 API Key，其他摘要设置不变。",
        "Picking one switches the base URL, model and API key right away; other summary settings stay as they are.",
      )}
    >
      <div style={{ display: "flex", flexWrap: "wrap", gap: 8, alignItems: "center" }}>
        <div style={{ flex: "1 1 260px", minWidth: 0 }}>
          <AppSelect
            disabled={busy || profiles.length === 0}
            onChange={(value) => void apply(value)}
            options={options}
            value={active?.id ?? currentValue}
          />
        </div>
        {naming ? null : (
          <Button
            disabled={busy}
            onClick={startNaming}
            title={t("先保存下方表单，再把 Base URL、Model 和 API Key 存为配置。", "Saves the form below first, then stores its base URL, model and API key as a profile.")}
            type="button"
            variant="secondary"
          >
            {t("保存当前为配置", "Save current as profile")}
          </Button>
        )}
      </div>
      {naming ? (
        <div style={{ display: "flex", flexWrap: "wrap", gap: 8, alignItems: "center", marginTop: 8 }}>
          <div style={{ flex: "1 1 220px", minWidth: 0 }}>
            <Input
              autoFocus
              maxLength={60}
              onChange={(event) => setName(event.target.value)}
              onKeyDown={(event) => {
                if (event.key === "Enter") {
                  event.preventDefault();
                  void saveCurrent();
                }
                if (event.key === "Escape") {
                  setNaming(false);
                }
              }}
              placeholder={t("配置名称，例如 Antigravity", "Profile name, e.g. Antigravity")}
              value={name}
            />
          </div>
          <Button disabled={busy || !name.trim()} onClick={() => void saveCurrent()} type="button">
            {t("保存", "Save")}
          </Button>
          <Button disabled={busy} onClick={() => setNaming(false)} type="button" variant="ghost">
            {t("取消", "Cancel")}
          </Button>
        </div>
      ) : null}
      {profiles.length > 0 ? (
        <ul style={{ listStyle: "none", margin: "8px 0 0", padding: 0, display: "grid", gap: 4 }}>
          {profiles.map((profile) => (
            <li
              key={profile.id}
              style={{ display: "flex", flexWrap: "wrap", alignItems: "center", gap: 8, fontSize: 13 }}
            >
              <span style={{ fontWeight: profile.active ? 600 : 400 }}>
                {profile.active ? "● " : ""}
                {profile.name}
              </span>
              <span style={{ opacity: 0.7, minWidth: 0, overflowWrap: "anywhere" }}>
                {profile.model} · {hostOf(profile.baseUrl)} · {profile.apiKeyHint}
              </span>
              <Button
                disabled={busy}
                onClick={() => void remove(profile)}
                style={{ marginLeft: "auto" }}
                type="button"
                variant="link"
              >
                {t("删除", "Delete")}
              </Button>
            </li>
          ))}
        </ul>
      ) : null}
    </Field>
  );
}
