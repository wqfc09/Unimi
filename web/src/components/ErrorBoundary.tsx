import { Component, type ErrorInfo, type ReactNode } from "react";

interface State {
  error?: Error;
}

// 页面或插件出错时只影响自己的区域，外壳与导航照常可用。
export class ErrorBoundary extends Component<{ children: ReactNode; label?: string }, State> {
  state: State = {};

  static getDerivedStateFromError(error: Error): State {
    return { error };
  }

  componentDidCatch(error: Error, info: ErrorInfo) {
    // 只记录组件栈，不记录请求内容或凭据（frontend-design-plan 第 6 节）。
    console.error("ui_error", this.props.label ?? "page", error.name, info.componentStack?.split("\n")[1]?.trim());
  }

  render() {
    if (!this.state.error) return this.props.children;
    return (
      <div role="alert" className="rounded-md border border-destructive/40 bg-card p-5">
        <p className="font-medium text-destructive">{this.props.label ?? "这个页面"}出错了，其余部分不受影响。</p>
        <p className="mt-1 text-sm text-muted-foreground">{this.state.error.message}</p>
        <button type="button" className="mt-3 text-sm text-primary underline-offset-2 hover:underline" onClick={() => this.setState({ error: undefined })}>
          重新加载这一块
        </button>
      </div>
    );
  }
}
