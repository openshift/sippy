Feature: Seasonal Sippy logo themes
  As a Sippy user
  I want the logo to reflect the holiday season
  So that using Sippy feels festive during the season

  Scenario: Holiday decorations appear during December
    Given a component readiness API
    And the browser clock is set to "2026-12-15T12:00:00"
    When I open the component readiness report
    Then the Sippy logo has holiday decorations

  Scenario: The regular logo returns on January 1
    Given a component readiness API
    And the browser clock is set to "2027-01-01T00:00:00"
    When I open the component readiness report
    Then the Sippy logo has no holiday decorations
