import {
  blankPanel,
  type Dashboard,
  homeDashboardId,
  type Panel,
} from "../../../shared/console";

/** A request panel divided by service. */
function requests(title: string, values: Panel["values"]): Panel {
  return { ...blankPanel, id: crypto.randomUUID(), title, values };
}
/**
 * A panel of what the router passed on, divided by service: every service
 * has it, whether or not it traces its own requests.
 */
function accesses(title: string, values: Panel["values"]): Panel {
  return { ...requests(title, values), data: "access" };
}

/** What the home page shows until someone saves their own. */
export function homeTemplate(): Dashboard {
  return {
    id: homeDashboardId,
    title: "ホーム",
    panels: [
      accesses("リクエスト数", [{ agg: "count", of: [] }]),
      accesses("失敗率", [{ agg: "ratio", of: ["failed"] }]),
      accesses("応答時間 p95", [{ agg: "p95", of: ["value"] }]),
      {
        ...blankPanel,
        id: crypto.randomUUID(),
        title: "ログ件数",
        data: "log",
        values: [{ agg: "count", of: [] }],
      },
    ],
  };
}

/** The panels a service's page shows, narrowed to that service. */
export function servicePanels(): Panel[] {
  return [
    { ...accesses("リクエスト数", [{ agg: "count", of: [] }]), group: "all" },
    { ...accesses("失敗率", [{ agg: "ratio", of: ["failed"] }]), group: "all" },
    {
      ...requests("応答時間 p95", [{ agg: "p95", of: ["value"] }]),
      group: "revision",
    },
    {
      ...blankPanel,
      title: "リビジョンごとの比較",
      wide: true,
      display: "pivot",
      values: [
        { agg: "count", of: [] },
        { agg: "ratio", of: ["failed"] },
        { agg: "p95", of: ["value"] },
      ],
      pivot: { row: "revision", column: "measure", mark: "table" },
    },
  ];
}
