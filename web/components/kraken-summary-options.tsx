"use client";

// Not upstream: copied into tgtldr's web/components by kraken's tldr-web Dockerfile and placed by one hook at the end
// of 系统配置 → 摘要引擎. kraken's own summary switches (GET/PUT /api/kraken-settings, kraken's tldr-app patches 7 and
// 12), saved as soon as they change, apart from the page's own save button. Today: attaching each chat's summary of
// the day before as context (like wxtldr), default on; and the daily digest's length, 完整 (default) or 精简.

import { useEffect, useState } from "react";
import { AppSelect } from "@/components/app-select";
import { useToast } from "@/components/toast";
import { Field } from "@/components/ui";

type DigestStyle = "full" | "concise";

export function KrakenSummaryOptions() {
  const toast = useToast();
  const [attach, setAttach] = useState<boolean | null>(null);
  const [digestStyle, setDigestStyle] = useState<DigestStyle | null>(null);

  useEffect(() => {
    let cancelled = false;
    fetch("/api/kraken-settings", { credentials: "include", cache: "no-store" })
      .then((response) => (response.ok ? response.json() : Promise.reject(new Error(String(response.status)))))
      .then((body) => {
        if (cancelled) return;
        setAttach(body.attachPreviousDaySummary !== false);
        setDigestStyle(body.digestStyle === "concise" ? "concise" : "full");
      })
      .catch(() => {
        if (cancelled) return;
        setAttach(true);
        setDigestStyle("full");
      });
    return () => {
      cancelled = true;
    };
  }, []);

  async function save(patch: Record<string, unknown>, rollback: () => void, success: string) {
    try {
      const response = await fetch("/api/kraken-settings", {
        method: "PUT",
        credentials: "include",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify(patch)
      });
      if (!response.ok) {
        const body = await response.json().catch(() => ({}));
        throw new Error(typeof body.error === "string" ? body.error : `${response.status} ${response.statusText}`);
      }
      toast.showSuccess(success);
    } catch (err) {
      rollback();
      toast.showError(`保存失败：${err instanceof Error ? err.message : String(err)}`);
    }
  }

  function changeAttach(next: boolean) {
    const previous = attach;
    setAttach(next);
    void save(
      { attachPreviousDaySummary: next },
      () => setAttach(previous),
      next ? "已开启：生成每日摘要时会附上前一天的摘要。" : "已关闭：生成每日摘要时不再附上前一天的摘要。"
    );
  }

  function changeDigestStyle(next: DigestStyle) {
    const previous = digestStyle;
    setDigestStyle(next);
    void save(
      { digestStyle: next },
      () => setDigestStyle(previous),
      next === "full"
        ? "已切换为完整：每日总览会保留每份摘要的全部主要结论。"
        : "已切换为精简：每日总览只挑几条重点。"
    );
  }

  return (
    <>
      <Field
        label="附上前一天的摘要作为背景"
        hint="开启后，每个群（和每个论坛一级版块）生成每日摘要时，会把它前一天的摘要放在聊天记录前面，只作背景：让模型接上延续的话题、点出有什么变化，而不重复昨天的内容。会多占一些上下文。改动立即生效，不需要点保存。"
      >
        <AppSelect
          disabled={attach === null}
          onChange={(value) => void changeAttach(value === "yes")}
          options={[
            { value: "yes", label: "启用" },
            { value: "no", label: "关闭" }
          ]}
          value={attach === false ? "no" : "yes"}
        />
      </Field>
      <Field
        label="每日总览篇幅"
        hint="完整：每份群组摘要“今日主要结论”里的每一条都写进每日总览，最重要的几件放在“今日重点”，其余按主题列在“各领域要点”，篇幅较长。精简：tgtldr 原版写法，只挑几条重点，并按前几天的总览去重，篇幅短，但会略掉不少要点。从下一次生成（包括重新生成）起生效，改动立即保存，不需要点保存。"
      >
        <AppSelect
          disabled={digestStyle === null}
          onChange={(value) => void changeDigestStyle(value === "concise" ? "concise" : "full")}
          options={[
            { value: "full", label: "完整" },
            { value: "concise", label: "精简" }
          ]}
          value={digestStyle ?? "full"}
        />
      </Field>
    </>
  );
}
