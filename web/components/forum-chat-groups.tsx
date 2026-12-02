"use client";

// Not upstream: copied into tgtldr's web/components by kraken's tldr-web Dockerfile and used by two hooks in
// chats-panel.tsx: ForumGroupedRows renders the table's rows, and ChatSelectBox sits in front of every row's avatar.
//
// Folding: the forum chats that kraken's tldr-app adds (chat_type "forum", titled "<forum> · <category>" or
// "<forum> · <category> › <sub-category>", username "<host>/c/…") go under one row per forum, folded by default, and
// each category's sub-categories under a row after it, which also names the sub-categories whose posts go into the
// category's one AI summary. Both start folded, and folded means only that row shows; a search query unfolds
// everything. Telegram chats follow, unchanged.
//
// Batch editing: every row has a checkbox, and the forum and sub-category rows have one for all their chats. While
// anything is selected, a bar at the bottom of the screen changes 消息保存, AI 总结, Telegram 推送, 摘要时间,
// 模型 override and 保留机器人消息 of all selected chats, through the same save API as the per-chat editor, and runs
// 加载历史消息 for them: one task for all selected forum categories (POST /api/forum-history-backfills, which reads
// the forum once, from its cache where possible), and upstream's own backfill for each Telegram chat. Its styles
// (and the row layout with a checkbox) are in forum-chat-groups.css.

import { createContext, Fragment, ReactNode, useContext, useEffect, useRef, useState } from "react";
import { createPortal } from "react-dom";
import { api } from "@/lib/api";
import type { BotSummaryDeliveryMode, Chat, HistoryBackfillTask } from "@/lib/types";
import { useToast } from "@/components/toast";
import { Button } from "@/components/ui";
import "./forum-chat-groups.css";

type ForumCategory = {
  name: string;
  chat: Chat | null;
  subs: Chat[];
};

type Forum = {
  key: string;
  name: string;
  chats: Chat[];
  categories: ForumCategory[];
};

type Selection = {
  has: (id: number) => boolean;
  set: (ids: number[], on: boolean) => void;
};

const SelectionContext = createContext<Selection | null>(null);

const toggleStyle = {
  display: "inline-flex",
  flexWrap: "wrap",
  alignItems: "baseline",
  gap: "0.25em 0.5em",
  padding: 0,
  border: 0,
  background: "none",
  color: "inherit",
  font: "inherit",
  textAlign: "left",
  cursor: "pointer"
} as const;

// A group row's checkbox and its fold button side by side, also where mobile turns the row into a card.
const groupLineStyle = { display: "flex", alignItems: "center", gap: 4, minWidth: 0 } as const;

const checkboxStyle = {
  width: 18,
  height: 18,
  flex: "none",
  alignSelf: "center",
  margin: "0 4px 0 0",
  accentColor: "var(--brand)",
  cursor: "pointer"
} as const;

// One row's checkbox, placed in upstream's ChatTableRow.
export function ChatSelectBox({ chat }: { chat: Chat }) {
  const selection = useContext(SelectionContext);
  if (!selection) {
    return null;
  }
  return (
    <input
      aria-label={`选择「${chat.title}」`}
      checked={selection.has(chat.id)}
      className="kraken-select-box"
      onChange={(event) => selection.set([chat.id], event.target.checked)}
      style={checkboxStyle}
      type="checkbox"
    />
  );
}

function GroupCheckbox({ ids, label }: { ids: number[]; label: string }) {
  const selection = useContext(SelectionContext);
  const ref = useRef<HTMLInputElement | null>(null);
  const count = selection ? ids.filter((id) => selection.has(id)).length : 0;
  useEffect(() => {
    if (ref.current) {
      ref.current.indeterminate = count > 0 && count < ids.length;
    }
  });
  if (!selection || ids.length === 0) {
    return null;
  }
  return (
    <input
      aria-label={label}
      checked={count === ids.length}
      onChange={() => selection.set(ids, count < ids.length)}
      ref={ref}
      style={{ ...checkboxStyle, marginRight: 8 }}
      type="checkbox"
    />
  );
}

export function ForumGroupedRows({
  allChats,
  botSummaryDeliveryMode,
  chats,
  expandAll,
  onSaved,
  renderRow
}: {
  allChats: Chat[];
  botSummaryDeliveryMode: BotSummaryDeliveryMode;
  chats: Chat[];
  expandAll: boolean;
  onSaved: () => Promise<void> | void;
  renderRow: (chat: Chat) => ReactNode;
}) {
  const [openForums, setOpenForums] = useState<Record<string, boolean>>({});
  const [openCategories, setOpenCategories] = useState<Record<string, boolean>>({});
  const [selected, setSelected] = useState<Set<number>>(() => new Set());
  const row = (chat: Chat) => <Fragment key={chat.id}>{renderRow(chat)}</Fragment>;
  const selection: Selection = {
    has: (id) => selected.has(id),
    set: (ids, on) =>
      setSelected((current) => {
        const next = new Set(current);
        for (const id of ids) {
          if (on) {
            next.add(id);
          } else {
            next.delete(id);
          }
        }
        return next;
      })
  };
  // Chats that disappeared from the list (none should) drop out of the selection.
  const selectedChats = allChats.filter((chat) => selected.has(chat.id));

  return (
    <SelectionContext.Provider value={selection}>
      {groupForums(chats).map((forum) => {
        const open = expandAll || openForums[forum.key] === true;
        const active = forum.chats.filter((chat) => chat.enabled || chat.summaryEnabled).length;
        return (
          <Fragment key={forum.key}>
            <tr className="data-row">
              <td colSpan={5}>
                <div style={groupLineStyle}>
                  <GroupCheckbox ids={forum.chats.map((chat) => chat.id)} label={`选择「${forum.name}」的全部版块`} />
                  <button
                    aria-expanded={open}
                    onClick={() => setOpenForums((current) => ({ ...current, [forum.key]: !open }))}
                    style={toggleStyle}
                    type="button"
                  >
                    <span aria-hidden="true">{open ? "▾" : "▸"}</span>
                    <strong style={{ whiteSpace: "nowrap" }}>{forum.name}</strong>
                    <span className="muted">
                      {forum.chats.length} 个版块{active > 0 ? ` · ${active} 个已启用` : ""} · AI 总结每个一级版块一份
                      {open ? "" : " · 点击展开全部版块"}
                    </span>
                  </button>
                </div>
              </td>
            </tr>
            {open
              ? forum.categories.map((category) => {
                  const key = `${forum.key}/${category.name}`;
                  const subsOpen = expandAll || openCategories[key] === true;
                  return (
                    <Fragment key={key}>
                      {category.chat ? row(category.chat) : null}
                      {category.subs.length > 0 ? (
                        <tr className="data-row">
                          <td colSpan={5} style={{ paddingTop: 8, paddingBottom: 8, paddingLeft: 48 }}>
                            <div style={groupLineStyle}>
                              <GroupCheckbox
                                ids={category.subs.map((sub) => sub.id)}
                                label={`选择「${category.name}」的全部子版块`}
                              />
                              <button
                                aria-expanded={subsOpen}
                                onClick={() =>
                                  setOpenCategories((current) => ({ ...current, [key]: !subsOpen }))
                                }
                                style={toggleStyle}
                                type="button"
                              >
                                <span aria-hidden="true">{subsOpen ? "▾" : "▸"}</span>
                                <span style={{ whiteSpace: "nowrap" }}>
                                  {category.name} 的 {category.subs.length} 个子版块
                                </span>
                                {subsOpen ? null : (
                                  <span className="muted">
                                    {category.subs.map((sub) => subName(sub)).join("、")}
                                  </span>
                                )}
                                {category.subs.some((sub) => sub.summaryEnabled) ? (
                                  <span className="muted">
                                    · 并入「{category.name}」AI 总结：
                                    {category.subs
                                      .filter((sub) => sub.summaryEnabled)
                                      .map((sub) => subName(sub))
                                      .join("、")}
                                  </span>
                                ) : null}
                              </button>
                            </div>
                          </td>
                        </tr>
                      ) : null}
                      {subsOpen ? category.subs.map(row) : null}
                    </Fragment>
                  );
                })
              : null}
          </Fragment>
        );
      })}
      {chats.filter((chat) => chat.chatType !== "forum").map(row)}
      <BatchBar
        botSummaryDeliveryMode={botSummaryDeliveryMode}
        onClear={() => setSelected(new Set())}
        onSaved={onSaved}
        onSelectAll={() => selection.set(chats.map((chat) => chat.id), true)}
        selectedChats={selectedChats}
        visibleCount={chats.length}
      />
    </SelectionContext.Provider>
  );
}

type BatchChoice = {
  enabled: "" | "yes" | "no";
  summaryEnabled: "" | "yes" | "no";
  deliveryMode: "" | Chat["deliveryMode"];
  summaryTimeLocal: string;
  model: "" | "default" | "custom";
  modelOverride: string;
  keepBotMessages: "" | "yes" | "no";
};

const noChange: BatchChoice = {
  enabled: "",
  summaryEnabled: "",
  deliveryMode: "",
  summaryTimeLocal: "",
  model: "",
  modelOverride: "",
  keepBotMessages: ""
};

function BatchBar({
  botSummaryDeliveryMode,
  onClear,
  onSaved,
  onSelectAll,
  selectedChats,
  visibleCount
}: {
  botSummaryDeliveryMode: BotSummaryDeliveryMode;
  onClear: () => void;
  onSaved: () => Promise<void> | void;
  onSelectAll: () => void;
  selectedChats: Chat[];
  visibleCount: number;
}) {
  const toast = useToast();
  const [mounted, setMounted] = useState(false);
  const [panel, setPanel] = useState<"edit" | "history" | null>(null);
  const [choice, setChoice] = useState<BatchChoice>(noChange);
  const [progress, setProgress] = useState<string | null>(null);
  const [historyMode, setHistoryMode] = useState("3");
  const [historyFrom, setHistoryFrom] = useState(() => localDate(-2));
  const [historyTo, setHistoryTo] = useState(() => localDate(0));
  useEffect(() => setMounted(true), []);
  if (!mounted || selectedChats.length === 0) {
    return null;
  }

  const patch: Partial<Chat> = {};
  if (choice.enabled) patch.enabled = choice.enabled === "yes";
  if (choice.summaryEnabled) patch.summaryEnabled = choice.summaryEnabled === "yes";
  if (choice.deliveryMode) patch.deliveryMode = choice.deliveryMode;
  if (choice.summaryTimeLocal.trim()) patch.summaryTimeLocal = choice.summaryTimeLocal.trim();
  if (choice.model === "default") patch.modelOverride = "";
  if (choice.model === "custom" && choice.modelOverride.trim()) patch.modelOverride = choice.modelOverride.trim();
  if (choice.keepBotMessages) patch.keepBotMessages = choice.keepBotMessages === "yes";
  const timeInvalid = choice.summaryTimeLocal.trim() !== "" && !/^([01]\d|2[0-3]):[0-5]\d$/.test(choice.summaryTimeLocal.trim());
  const canApply = Object.keys(patch).length > 0 && !timeInvalid && progress === null;

  async function apply() {
    const targets = selectedChats;
    const failed: string[] = [];
    for (let index = 0; index < targets.length; index++) {
      const chat = targets[index];
      setProgress(`正在保存 ${index + 1}/${targets.length}…`);
      try {
        await api.saveChat({ ...chat, ...patch });
      } catch (err) {
        failed.push(`「${chat.title}」：${err instanceof Error ? err.message : String(err)}`);
      }
    }
    setProgress(null);
    await onSaved();
    if (failed.length > 0) {
      toast.showError(`${targets.length - failed.length} 个已保存，${failed.length} 个失败。${failed.join("；")}`);
      return;
    }
    toast.showSuccess(`已批量修改 ${targets.length} 个群组。`);
    setChoice(noChange);
    setPanel(null);
  }

  const forumChats = selectedChats.filter((chat) => chat.chatType === "forum");
  const telegramChats = selectedChats.filter((chat) => chat.chatType !== "forum");
  const fromDate = historyMode === "custom" ? historyFrom : localDate(1 - Number(historyMode));
  const toDate = historyMode === "custom" ? historyTo : localDate(0);
  const rangeInvalid = !fromDate || !toDate || fromDate > toDate;

  async function startBackfill() {
    setProgress("正在开始…");
    try {
      if (forumChats.length > 0) {
        const response = await fetch("/api/forum-history-backfills", {
          method: "POST",
          credentials: "include",
          headers: { "Content-Type": "application/json" },
          body: JSON.stringify({ chatIds: forumChats.map((chat) => chat.id), fromDate, toDate })
        });
        const body = await response.json().catch(() => ({}));
        if (!response.ok) {
          throw new Error(typeof body.error === "string" ? body.error : `${response.status} ${response.statusText}`);
        }
        toast.watchHistoryBackfill(body as HistoryBackfillTask);
      }
      for (const chat of telegramChats) {
        toast.watchHistoryBackfill(await api.startHistoryBackfill(chat.id, fromDate, toDate));
      }
      setPanel(null);
    } catch (err) {
      toast.showError(`加载历史消息失败：${err instanceof Error ? err.message : String(err)}`);
    } finally {
      setProgress(null);
    }
  }

  const select = (key: keyof BatchChoice, options: [string, string][]) => (
    <select
      className="input"
      onChange={(event) => setChoice((current) => ({ ...current, [key]: event.target.value }))}
      style={{ minHeight: 44, padding: "8px 12px" }}
      value={choice[key]}
    >
      {options.map(([value, label]) => (
        <option key={value} value={value}>
          {label}
        </option>
      ))}
    </select>
  );
  const field = (label: string, control: ReactNode) => (
    <label style={{ display: "grid", gap: 6, fontSize: "0.9rem" }}>
      <span className="muted">{label}</span>
      {control}
    </label>
  );

  return createPortal(
    <div aria-label="批量修改" className="kraken-batch-bar" role="region">
      {panel === "edit" ? (
        <div className="kraken-batch-fields">
          {field("消息保存", select("enabled", [["", "不变"], ["yes", "启用"], ["no", "停用"]]))}
          {field("AI 总结", select("summaryEnabled", [["", "不变"], ["yes", "启用"], ["no", "停用"]]))}
          {field(
            "Telegram 推送",
            select("deliveryMode", [
              ["", "不变"],
              ["dashboard", "不参与，仅网页查看"],
              ["bot", botSummaryDeliveryMode === "daily_digest" ? "纳入每日总览" : "参与推送"]
            ])
          )}
          {field(
            "摘要时间",
            <input
              aria-invalid={timeInvalid}
              className="input"
              onChange={(event) => setChoice((current) => ({ ...current, summaryTimeLocal: event.target.value }))}
              placeholder="不变（如 09:00）"
              style={{ minHeight: 44, padding: "8px 12px" }}
              value={choice.summaryTimeLocal}
            />
          )}
          {field("模型 override", select("model", [["", "不变"], ["default", "清空，用默认模型"], ["custom", "改为…"]]))}
          {choice.model === "custom"
            ? field(
                "模型名称",
                <input
                  className="input"
                  onChange={(event) => setChoice((current) => ({ ...current, modelOverride: event.target.value }))}
                  placeholder="例如 gemini-4-argon"
                  style={{ minHeight: 44, padding: "8px 12px" }}
                  value={choice.modelOverride}
                />
              )
            : null}
          {field("保留机器人消息", select("keepBotMessages", [["", "不变"], ["yes", "保留"], ["no", "过滤"]]))}
        </div>
      ) : null}
      {panel === "history" ? (
        <>
          <div className="kraken-batch-fields">
            {field(
              "时间范围",
              <select
                className="input"
                onChange={(event) => setHistoryMode(event.target.value)}
                style={{ minHeight: 44, padding: "8px 12px" }}
                value={historyMode}
              >
                <option value="1">最近 1 天</option>
                <option value="3">最近 3 天</option>
                <option value="7">最近 7 天</option>
                <option value="30">最近 30 天</option>
                <option value="custom">自定义日期范围</option>
              </select>
            )}
            {historyMode === "custom"
              ? field(
                  "开始日期",
                  <input
                    className="input"
                    onChange={(event) => setHistoryFrom(event.target.value)}
                    style={{ minHeight: 44, padding: "8px 12px" }}
                    type="date"
                    value={historyFrom}
                  />
                )
              : null}
            {historyMode === "custom"
              ? field(
                  "结束日期",
                  <input
                    className="input"
                    onChange={(event) => setHistoryTo(event.target.value)}
                    style={{ minHeight: 44, padding: "8px 12px" }}
                    type="date"
                    value={historyTo}
                  />
                )
              : null}
          </div>
          <p className="muted" style={{ margin: "0 0 12px", fontSize: "0.9rem" }}>
            将回补 {fromDate} 到 {toDate} 的消息。
            {forumChats.length > 0
              ? `论坛版块（${forumChats.length} 个）一起读一遍论坛：读过的部分直接用缓存，其余每秒一页，每天约 3 分钟。`
              : ""}
            {telegramChats.length > 0 ? `Telegram 群组（${telegramChats.length} 个）各自回补。` : ""}
          </p>
        </>
      ) : null}
      <div className="kraken-batch-actions">
        <strong style={{ marginRight: 4 }}>已选 {selectedChats.length} 个</strong>
        {panel === "edit" ? (
          <Button disabled={!canApply} onClick={() => void apply()} type="button">
            {progress ?? `应用到 ${selectedChats.length} 个群组`}
          </Button>
        ) : null}
        {panel === "history" ? (
          <Button disabled={rangeInvalid || progress !== null} onClick={() => void startBackfill()} type="button">
            {progress ?? `开始加载（${selectedChats.length} 个）`}
          </Button>
        ) : null}
        {panel === null ? (
          <>
            <Button onClick={() => setPanel("edit")} type="button">
              批量修改…
            </Button>
            <Button onClick={() => setPanel("history")} type="button" variant="secondary">
              加载历史消息…
            </Button>
          </>
        ) : (
          <Button disabled={progress !== null} onClick={() => setPanel(null)} type="button" variant="secondary">
            收起
          </Button>
        )}
        {selectedChats.length < visibleCount ? (
          <Button disabled={progress !== null} onClick={onSelectAll} type="button" variant="ghost">
            全选当前列表（{visibleCount}）
          </Button>
        ) : null}
        <Button disabled={progress !== null} onClick={onClear} type="button" variant="ghost">
          取消选择
        </Button>
      </div>
    </div>,
    document.body
  );
}

// The browser's local date, offset by whole days, as YYYY-MM-DD (like upstream's 加载历史消息 range).
function localDate(offsetDays: number) {
  const now = new Date();
  now.setDate(now.getDate() + offsetDays);
  return new Date(now.getTime() - now.getTimezoneOffset() * 60_000).toISOString().slice(0, 10);
}

function groupForums(chats: Chat[]): Forum[] {
  const forums = new Map<string, Forum>();
  for (const chat of chats) {
    if (chat.chatType !== "forum") {
      continue;
    }
    const key = chat.username.split("/")[0] || chat.title;
    const [name, path] = splitOnce(chat.title, " · ");
    const [top, sub] = splitOnce(path || name, " › ");
    let forum = forums.get(key);
    if (!forum) {
      forum = { key, name: path ? name : key, chats: [], categories: [] };
      forums.set(key, forum);
    }
    forum.chats.push(chat);
    let category = forum.categories.find((item) => item.name === top);
    if (!category) {
      category = { name: top, chat: null, subs: [] };
      forum.categories.push(category);
    }
    if (sub) {
      category.subs.push(chat);
    } else {
      category.chat = chat;
    }
  }
  const byName = (a: string, b: string) => a.localeCompare(b, "zh-Hans-CN");
  for (const forum of forums.values()) {
    forum.categories.sort((a, b) => byName(a.name, b.name));
    for (const category of forum.categories) {
      category.subs.sort((a, b) => byName(subName(a), subName(b)));
    }
  }
  return [...forums.values()].sort((a, b) => byName(a.name, b.name));
}

function subName(chat: Chat) {
  const index = chat.title.lastIndexOf(" › ");
  return index >= 0 ? chat.title.slice(index + 3) : chat.title;
}

function splitOnce(value: string, separator: string): [string, string] {
  const index = value.indexOf(separator);
  return index >= 0 ? [value.slice(0, index), value.slice(index + separator.length)] : [value, ""];
}
