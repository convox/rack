const { spawn } = require('child_process');

exports.handler = async function(event, context) {
  process.env['PROVIDER'] = 'aws';

  console.log('event', event);
  console.log('context', context);

  await new Promise((resolve, reject) => {
    const child = spawn('./main', [JSON.stringify(event)], { stdio: 'inherit' });

    child.on('error', reject);
    child.on('close', (code) => {
      if (code !== 0) {
        reject(new Error('Process exited with non-zero status code: ' + code));
      } else {
        resolve();
      }
    });
  });
};

exports.external = exports.handler;
