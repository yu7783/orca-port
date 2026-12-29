// 画面全体で共有する状態。
export const S = {
  snap: null,      // 最新の Snapshot
  models: [],
  gate: null,
  cost: null,
  features: null,
  role: 'admin',   // admin, queue, view
  device: '',
  online: false,
  lastDataAt: null,
  lastMessage: 0,
  offset: 0,       // 画面の時計 − サーバーの時計
  view: 'queue',
  refresh: async () => {},
};
export const isAdmin = () => S.role === 'admin';
export const canQueue = () => S.role === 'admin' || S.role === 'queue';
export const bundle = (id) => S.snap && S.snap.bundles.find((b) => b.id === id);
