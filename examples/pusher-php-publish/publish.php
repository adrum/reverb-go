<?php
// Publish an event to reverb-go using pusher-php-server — the exact library
// Laravel's BroadcastManager uses behind the scenes when broadcasting to a
// Pusher-compatible driver. If this works, "Laravel publishing to reverb-go"
// works.
//
// Usage:
//   composer install
//   php publish.php <channel> <event> <json-data>

require __DIR__ . '/vendor/autoload.php';

$channel = $argv[1] ?? 'public-room';
$event   = $argv[2] ?? 'new-message';
$data    = json_decode($argv[3] ?? '{"text":"hello from php"}', true);

$pusher = new Pusher\Pusher(
    getenv('REVERB_APP_KEY')    ?: 'app-key',
    getenv('REVERB_APP_SECRET') ?: 'app-secret',
    getenv('REVERB_APP_ID')     ?: 'local',
    [
        'host'    => getenv('REVERB_HOST') ?: '127.0.0.1',
        'port'    => (int)(getenv('REVERB_PORT') ?: 8080),
        'scheme'  => 'http',
        'useTLS'  => false,
    ],
);

$result = $pusher->trigger($channel, $event, $data);
echo "published ok: ", json_encode($result), "\n";
