import { expect, test } from 'bun:test';
import { EvaluationsPage } from '../features/evaluations/EvaluationsPage';
import { router } from './router';

test('evaluation list routes render the synchronous page on first mount', () => {
  for (const path of ['/evaluations', '/workspaces/default/evaluations']) {
    const match = router.matchRoutes(path).at(-1)!;
    expect(router.routesById[match.routeId].options.component).toBe(EvaluationsPage);
  }
});
