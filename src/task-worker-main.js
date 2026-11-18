import {taskWorker} from './task-worker.js';

// Agent templates may set PATH for mounted kubectl. Keep the bundled Go
// toolchain available to the coding CLI and Skaffold's ko builder as well.
if (!(process.env.PATH || '').split(':').includes('/usr/local/go/bin')) {
  process.env.PATH = `/usr/local/go/bin:${process.env.PATH || '/usr/local/bin:/usr/bin:/bin'}`;
}
await taskWorker();
process.exit(process.exitCode || 0);
