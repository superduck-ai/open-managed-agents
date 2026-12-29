import { Component, type ErrorInfo, type ReactNode } from 'react';

type OptionalLazyBoundaryProps = {
  children: ReactNode;
  fallback?: ReactNode;
};

type OptionalLazyBoundaryState = {
  hasError: boolean;
};

export class OptionalLazyBoundary extends Component<OptionalLazyBoundaryProps, OptionalLazyBoundaryState> {
  state: OptionalLazyBoundaryState = { hasError: false };

  static getDerivedStateFromError(): OptionalLazyBoundaryState {
    return { hasError: true };
  }

  componentDidCatch(_error: unknown, _info: ErrorInfo) {}

  render() {
    if (this.state.hasError) {
      return this.props.fallback ?? null;
    }
    return this.props.children;
  }
}
