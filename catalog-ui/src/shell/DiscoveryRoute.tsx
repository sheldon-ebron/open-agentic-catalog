import { useEffect, useState, type ComponentType } from "react";
import type { WorkspaceProps } from "../views/workspace";

type RouteResult =
  { component: ComponentType<WorkspaceProps> } | { error: unknown };

/** Mount the admitted workspace as soon as its module is ready. */
export function DiscoveryRoute(props: WorkspaceProps) {
  const [result, setResult] = useState<RouteResult>();
  useEffect(() => {
    let current = true;
    void import("../views/DiscoveryWorkspace").then(
      ({ default: component }) => {
        if (current) setResult({ component });
      },
      (error: unknown) => {
        if (current) setResult({ error });
      },
    );
    return () => {
      current = false;
    };
  }, []);

  if (!result)
    return (
      <p>
        <output>Loading Catalog...</output>
      </p>
    );
  if ("error" in result) throw result.error;
  const Workspace = result.component;
  return <Workspace {...props} />;
}
