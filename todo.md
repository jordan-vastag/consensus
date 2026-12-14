# TODO

Requirements - ordered by most important to least important from top to bottom.

## Security

- If bots get past the honeypot, add Cloudflare Turnstile to the feedback form and consider IP-based rate limiting on /api/user-message

## Bugs

- Move to Review mode flow blocked by a user submitting their votes then leaving the browser. Once their votes are submitted, they should not have to stay in the browser to wait.

## MVP

### Functional

- Swipe left/right action for yes/no voting

### Non-Functional

- Deployment config
- Logging

- Health metrics (Prometheus -> Grafana)
  - Total requests
  - Error rate
  - Saturation

## Future

### Functional

- Asynchronous mode
  - Opt-in notification when everyone has added choices

- Option to let people vote without adding choices

- Option to anonymize choices

- View votes for each choice on results page

- Dark mode (WIP)

- Share session modal with native mobile share integration

- Choice integrations
  - Letterboxd
  - Restaurants (Google Maps places API)
  - AirBnb ?

### Non-Functional

- Usage metrics
  - Session details
